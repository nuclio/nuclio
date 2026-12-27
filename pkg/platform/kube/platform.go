/*
Copyright 2023 The Nuclio Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kube

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/nop"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/annotations"
	"github.com/nuclio/nuclio/pkg/containerimagebuilderpusher"
	"github.com/nuclio/nuclio/pkg/errgroup"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform"
	"github.com/nuclio/nuclio/pkg/platform/abstract"
	"github.com/nuclio/nuclio/pkg/platform/abstract/project"
	externalproject "github.com/nuclio/nuclio/pkg/platform/abstract/project/external"
	"github.com/nuclio/nuclio/pkg/platform/abstract/project/internalc/kube"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio"
	"github.com/nuclio/nuclio/pkg/platform/kube/logProxy"
	"github.com/nuclio/nuclio/pkg/platform/kube/logProxy/elastic"
	"github.com/nuclio/nuclio/pkg/platform/kube/utils"
	"github.com/nuclio/nuclio/pkg/platformconfig"
	"github.com/nuclio/nuclio/pkg/processor/trigger/cron"

	"github.com/mitchellh/mapstructure"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/opa-client"
	"github.com/nuclio/zap"
	"github.com/samber/lo"
	"k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Platform struct {
	*abstract.Platform
	deployer            *nuclioclient.Deployer
	getter              *nuclioclient.Getter
	updater             *nuclioclient.Updater
	deleter             *nuclioclient.Deleter
	kubeconfigPath      string
	consumer            *nuclioclient.Consumer
	projectsClient      project.Client
	projectsCache       *cache.Expiring
	apiGatewayScrubber  *platform.APIGatewayScrubber
	elasticSearchClient logProxy.LogProxy
	defaultProxySource  platform.ProxyLogsSource
}

const Mib = 1048576

func NewProjectsClient(platform *Platform, platformConfiguration *platformconfig.Config) (project.Client, error) {

	// create kube projects client
	kubeProjectsClient, err := kube.NewClient(platform.Logger, platform, platform.consumer)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create internal projects client (kube)")
	}

	if platformConfiguration.ProjectsLeader != nil {

		// wrap external client around kube projects client as internal client
		return externalproject.NewClient(platform.Logger,
			kubeProjectsClient,
			platformConfiguration,
			newDashboardDeploymentReadyChecker(platform.consumer.KubeClientSet,
				common.ResolveDefaultNamespace(platform.DefaultNamespace)))
	}

	return kubeProjectsClient, nil
}

// NewPlatform instantiates a new kubernetes platform
func NewPlatform(ctx context.Context,
	parentLogger logger.Logger,
	platformConfiguration *platformconfig.Config,
	defaultNamespace string,
	defaultRunRegistryURL string) (*Platform, error) {
	newPlatform := &Platform{}

	// create base
	newAbstractPlatform, err := abstract.NewPlatform(parentLogger, newPlatform, platformConfiguration, defaultNamespace)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create an abstract platform")
	}

	// init platform
	newPlatform.Platform = newAbstractPlatform

	// we run GetKubeConfigClientCmdByKubeconfigPath in order to check if we are running in k8s
	// empty error means that the kubeconfig path was found, the configuration at this path exists and can be loaded successfully
	// if error is not nil, we leave kubeconfigPath empty and use the in-cluster k8s configuration when creating the consumer below
	if _, err := common.GetKubeConfigClientCmdByKubeconfigPath(platformConfiguration.Kube.KubeConfigPath); err == nil {
		newPlatform.kubeconfigPath = common.GetKubeconfigPath(platformConfiguration.Kube.KubeConfigPath)
	}

	// create consumer
	newPlatform.consumer, err = nuclioclient.NewConsumer(ctx, newPlatform.Logger, newPlatform.kubeconfigPath)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create a consumer")
	}

	// create deployer
	newPlatform.deployer, err = nuclioclient.NewDeployer(newPlatform.Logger, newPlatform.consumer, newPlatform, defaultRunRegistryURL)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create a deployer")
	}

	// create getter
	newPlatform.getter, err = nuclioclient.NewGetter(newPlatform.Logger, newPlatform)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create a getter")
	}

	// create deleter
	newPlatform.deleter, err = nuclioclient.NewDeleter(newPlatform.Logger, newPlatform)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create a deleter")
	}

	// create updater
	newPlatform.updater, err = nuclioclient.NewUpdater(newPlatform.Logger, newPlatform.consumer, newPlatform)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create an updater")
	}

	newPlatform.defaultProxySource = platform.ProxyLogsSourceK8s

	if platformConfiguration.Kube.ElasticSearchConfig != nil {
		// create elastic search client
		newPlatform.elasticSearchClient, err = elastic.CreateLogProxy(newPlatform.Logger, platformConfiguration.Kube.ElasticSearchConfig)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to create elasticsearch client")
		}

		newPlatform.defaultProxySource = platform.ProxyLogsSourceES
	}
	// set kubeClientSet for Function Scrubber
	newPlatform.FunctionScrubber = functionconfig.NewScrubber(parentLogger,
		platformConfiguration.SensitiveFields.CompileSensitiveFieldsRegex(),
		newPlatform.consumer.KubeClientSet,
	)

	// create api gateway scrubber
	newPlatform.apiGatewayScrubber = platform.NewAPIGatewayScrubber(parentLogger, platform.GetAPIGatewaySensitiveField(),
		newPlatform.consumer.KubeClientSet)

	// create projects client
	newPlatform.projectsClient, err = NewProjectsClient(newPlatform, platformConfiguration)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create projects client")
	}

	newPlatform.projectsCache = cache.NewExpiring()

	return newPlatform, nil
}

func (p *Platform) Initialize(ctx context.Context) error {
	if err := p.projectsClient.Initialize(ctx); err != nil {
		return errors.Wrap(err, "Failed to initialize projects client")
	}

	return nil
}

// CreateFunction will deploy a processor image to the platform (optionally building it, if source is provided)
func (p *Platform) CreateFunction(ctx context.Context, createFunctionOptions *platform.CreateFunctionOptions) (
	*platform.CreateFunctionResult, error) {

	var err error
	var existingFunctionInstance *nuclioio.NuclioFunction
	var existingFunctionConfig *functionconfig.ConfigWithStatus

	// make sure container builder is initialized
	if err := p.InitializeContainerBuilder(); err != nil {
		return nil, errors.Wrap(err, "Failed to initialize container builder")
	}

	if err := p.enrichAndValidateFunctionConfig(ctx, &createFunctionOptions.FunctionConfig, createFunctionOptions.AutofixConfiguration); err != nil {
		return nil, errors.Wrap(err, "Failed to enrich and validate a function configuration")
	}

	// Check OPA permissions. Retry on a deny to absorb the OPA manifest-propagation lag after a
	// freshly-created project: the function-create grant may not be live in OPA yet when a
	// deploy is fired right after project creation. A genuine denial still 403s (after the window).
	permissionOptions := createFunctionOptions.PermissionOptions
	if err := p.EnsureFunctionCreateAuthorized(ctx,
		createFunctionOptions.FunctionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName],
		createFunctionOptions.FunctionConfig.Meta.Name,
		&permissionOptions); err != nil {
		return nil, errors.Wrap(err, "Failed authorizing OPA permissions for resource")
	}

	// it's possible to pass a function without specifying any meta in the request, in that case skip getting existing function
	// with appropriate namespace and name
	// e.g. ./nuctl deploy --path /path/to/function-with-function.yaml (function.yaml specifying the name and namespace)
	// TODO: We should enrich the createFunctionOptions.FunctionConfig meta & spec before reaching here
	// And delete this check
	if createFunctionOptions.FunctionConfig.Meta.Namespace != "" &&
		createFunctionOptions.FunctionConfig.Meta.Name != "" {
		existingFunctionInstance, existingFunctionConfig, err =
			p.getFunctionInstanceAndConfig(ctx,
				&platform.GetFunctionsOptions{
					Namespace:             createFunctionOptions.FunctionConfig.Meta.Namespace,
					Name:                  createFunctionOptions.FunctionConfig.Meta.Name,
					ResourceVersion:       createFunctionOptions.FunctionConfig.Meta.ResourceVersion,
					EnrichWithAPIGateways: true,
				})
		if err != nil {
			return nil, errors.Wrap(err, "Failed to get an existing function configuration")
		}
	}

	// if function exists, perform some validation with new function create options
	if err := p.ValidateCreateFunctionOptionsAgainstExistingFunctionConfig(ctx,
		existingFunctionConfig,
		createFunctionOptions); err != nil {
		return nil, errors.Wrap(err, "Failed to validate a function configuration against an existing configuration")
	}

	// block the deploy while the function still waits for the authentication migration, or the two writes
	// would race and one of them would be lost. Checked here, before the deploy starts, so a rejection
	// never leaves the function in error state
	if existingFunctionInstance != nil {
		if err := p.checkNotMigratedToFunctionAuthentication("Function",
			existingFunctionInstance.Name,
			existingFunctionInstance.Labels); err != nil {
			return nil, err
		}
	} else {

		// created while function-level authentication is already on, so there is nothing to migrate on it
		createFunctionOptions.FunctionConfig.Meta.Labels = p.stampMigratedToFunctionAuthentication(
			createFunctionOptions.FunctionConfig.Meta.Labels)
	}

	// wrap logger
	logStream, err := abstract.NewLogStream("deployer", nucliozap.InfoLevel, createFunctionOptions.Logger)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create a log stream")
	}

	// save the log stream for the name
	p.DeployLogStreams.Store(createFunctionOptions.FunctionConfig.Meta.GetUniqueID(), logStream)

	// replace logger
	createFunctionOptions.Logger = logStream.GetLogger()

	// called when function creation failed, update function status with failure
	reportCreationError := func(creationError error, briefErrorsMessage string, clearCallStack bool) error {
		errorStack := bytes.Buffer{}
		errors.PrintErrorStack(&errorStack, creationError, 20)

		// cut messages that are too big
		if errorStack.Len() >= 4*Mib {
			errorStack.Truncate(4 * Mib)
		}

		// when no brief error message was passed - infer it from the creation error
		if briefErrorsMessage == "" {
			rootCause := errors.RootCause(creationError)

			// when clearCallStack is requested and there's a root cause - set it to be the specific root cause
			if clearCallStack && rootCause != nil {
				briefErrorsMessage = rootCause.Error()

				// otherwise, set it to be the whole error stack
			} else {
				briefErrorsMessage = errorStack.String()
			}
		}

		if clearCallStack {
			briefErrorsMessage = p.clearCallStack(briefErrorsMessage)
		}

		// low severity to not over log in the warning
		createFunctionOptions.Logger.DebugWithCtx(ctx, "Function creation failed, brief error message extracted",
			"briefErrorsMessage", briefErrorsMessage)

		functionStatus := &functionconfig.Status{
			State:   functionconfig.FunctionStateError,
			Message: briefErrorsMessage,
		}
		if existingFunctionInstance != nil {

			// preserve invocation metadata for when function become healthy again
			functionStatus.HTTPPort = existingFunctionInstance.Status.HTTPPort
			functionStatus.ExternalInvocationURLs = existingFunctionInstance.Status.ExternalInvocationURLs
			functionStatus.InternalInvocationURLs = existingFunctionInstance.Status.InternalInvocationURLs
			functionStatus.Logs = existingFunctionInstance.Status.Logs

			// if function deployment ended up with unhealthy, due to unstable Kubernetes env that lead
			// to failing on waiting for function readiness.
			// it is desired to preserve the function unhealthiness state set by the controller, to allow
			// function recovery later on, when Kubernetes become stable
			// alternatively, set function in error state to indicate deployment has failed
			if existingFunctionInstance.Status.State == functionconfig.FunctionStateUnhealthy {
				functionStatus.State = functionconfig.FunctionStateUnhealthy
			}
		}

		if functionStatus.State == functionconfig.FunctionStateUnhealthy {
			createFunctionOptions.Logger.WarnWithCtx(ctx, "Function deployment failed, setting state to unhealthy. The issue might be transient or require manual redeployment",
				"err", errorStack.String())
		} else {
			createFunctionOptions.Logger.WarnWithCtx(ctx, "Function creation failed, setting state to error",
				"err", errorStack.String())
		}

		// create or update the function. The possible creation needs to happen here, since on cases of
		// early build failures we might get here before the function CR was created. After this point
		// it is guaranteed to be created and updated with the reported error state
		if _, err := p.deployer.CreateOrUpdateFunction(ctx,
			existingFunctionInstance,
			createFunctionOptions,
			functionStatus,
		); err != nil {
			return errors.Wrap(err, "Failed to create or update function")
		}
		return nil
	}

	// the builder may update the configuration, so we have to create the function in the platform only after
	// the builder does that
	onAfterConfigUpdated := func() error {
		var err error

		// enrich and validate again because it may not be valid after config was updated by external code entry type
		if err := p.enrichAndValidateFunctionConfig(ctx, &createFunctionOptions.FunctionConfig, createFunctionOptions.AutofixConfiguration); err != nil {
			return errors.Wrap(err, "Failed to enrich and validate an updated function configuration")
		}

		existingFunctionInstance, err = p.getFunction(ctx,
			&platform.GetFunctionsOptions{
				Namespace:       createFunctionOptions.FunctionConfig.Meta.Namespace,
				Name:            createFunctionOptions.FunctionConfig.Meta.Name,
				ResourceVersion: createFunctionOptions.FunctionConfig.Meta.ResourceVersion,
			})
		if err != nil {
			return errors.Wrap(err, "Failed to get a function")
		}

		// if the function already exists then it either doesn't have the FunctionAnnotationSkipDeploy annotation, or it
		// was imported and has the annotation, but on this recreate it shouldn't. So the annotation should be removed.
		if existingFunctionInstance != nil {
			createFunctionOptions.FunctionConfig.Meta.RemoveSkipDeployAnnotation()
		}

		// create or update the function if it exists. If functionInstance is nil, the function will be created
		// with the configuration and status. if it exists, it will be updated with the configuration and status.
		// the goal here is for the function to exist prior to building so that it is gettable
		existingFunctionInstance, err = p.deployer.CreateOrUpdateFunction(ctx,
			existingFunctionInstance,
			createFunctionOptions,
			&functionconfig.Status{
				State: functionconfig.FunctionStateBuilding,
			})
		if err != nil {
			return errors.Wrap(err, "Failed to create or update a function before build")
		}

		// indicate that the creation state has been updated
		if createFunctionOptions.CreationStateUpdated != nil {
			createFunctionOptions.CreationStateUpdated <- true
		}

		return nil
	}

	// called after function was built
	onAfterBuild := func(buildResult *platform.CreateFunctionBuildResult,
		buildErr error) (*platform.CreateFunctionResult, error) {

		skipDeploy := functionconfig.ShouldSkipDeploy(createFunctionOptions.FunctionConfig.Meta.Annotations)

		// after a function build (or skip-build) if the annotation FunctionAnnotationSkipBuild exists, it should be removed
		// so next time, the build will happen. (skip-deploy will be removed on next update so the controller can use the
		// annotation as well).
		createFunctionOptions.FunctionConfig.Meta.RemoveSkipBuildAnnotation()

		if buildErr != nil {

			// try to report the error
			reportingErr := reportCreationError(buildErr, "", false)
			if reportingErr != nil {
				p.Logger.ErrorWithCtx(ctx, "Failed to report a creation error",
					"reportingErr", reportingErr,
					"buildErr", buildErr)
				return nil, reportingErr
			}
			return nil, buildErr
		}

		if err := p.setScaleToZeroSpec(&createFunctionOptions.FunctionConfig.Spec); err != nil {
			return nil, errors.Wrap(err, "Failed to set the scale-to-zero spec")
		}

		if skipDeploy {
			p.Logger.InfoWithCtx(ctx,
				"Skipping function deployment",
				"functionName", createFunctionOptions.FunctionConfig.Meta.Name,
				"functionNamespace", createFunctionOptions.FunctionConfig.Meta.Namespace)

			if _, err := p.deployer.CreateOrUpdateFunction(ctx,
				existingFunctionInstance,
				createFunctionOptions,
				&functionconfig.Status{
					State: functionconfig.FunctionStateImported,
				}); err != nil {
				return nil, errors.Wrap(err, "Failed to create/update imported function")
			}

			return &platform.CreateFunctionResult{
				CreateFunctionBuildResult: platform.CreateFunctionBuildResult{
					Image:                 createFunctionOptions.FunctionConfig.Spec.Image,
					UpdatedFunctionConfig: createFunctionOptions.FunctionConfig,
				},
			}, nil
		}

		createFunctionResult, updatedFunctionInstance, briefErrorsMessage, deployErr := p.deployer.Deploy(ctx,
			existingFunctionInstance,
			createFunctionOptions)

		// update the function instance (after the deployment)
		if updatedFunctionInstance != nil {
			existingFunctionInstance = updatedFunctionInstance
		}

		if deployErr != nil {

			// try to report the error
			reportingErr := reportCreationError(deployErr, briefErrorsMessage, true)
			if reportingErr != nil {
				p.Logger.ErrorWithCtx(ctx, "Failed to report a deployment error",
					"reportingErr", reportingErr.Error(),
					"buildErr", buildErr)
				return nil, reportingErr
			}

			return nil, deployErr
		}

		return createFunctionResult, nil
	}

	// do the deploying in the abstract base class
	return p.HandleDeployFunction(ctx, existingFunctionConfig, createFunctionOptions, onAfterConfigUpdated, onAfterBuild)
}

func (p *Platform) EnrichFunctionConfig(ctx context.Context, functionConfig *functionconfig.Config) error {
	if err := p.Platform.EnrichFunctionConfig(ctx, functionConfig); err != nil {
		return err
	}

	if err := p.enrichHTTPTriggers(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "Failed to enrich http trigger")
	}

	// enrich function tolerations
	if functionConfig.Spec.Tolerations == nil && p.Config.Kube.DefaultFunctionTolerations != nil {
		p.Logger.DebugWithCtx(ctx,
			"Enriching function tolerations",
			"functionName", functionConfig.Meta.Name,
			"tolerations", p.Config.Kube.DefaultFunctionTolerations)
		functionConfig.Spec.Tolerations = p.Config.Kube.DefaultFunctionTolerations
	}

	// enrich function pod priority class name
	if functionConfig.Spec.PriorityClassName == "" && p.Config.Kube.DefaultFunctionPriorityClassName != "" {
		p.Logger.DebugWithCtx(ctx,
			"Enriching pod priority class name",
			"functionName", functionConfig.Meta.Name,
			"priorityClassName", p.Config.Kube.DefaultFunctionPriorityClassName)
		functionConfig.Spec.PriorityClassName = p.Config.Kube.DefaultFunctionPriorityClassName
	}

	p.enrichFunctionPreemptionSpec(ctx, p.Config.Kube.PreemptibleNodes, functionConfig)
	p.enrichInitContainersSpec(functionConfig)
	p.enrichSidecarsSpec(functionConfig)
	utils.EnrichProbe(&functionConfig.Spec.ReadinessProbe, p.Config.Kube.DefaultReadinessProbe)
	utils.EnrichProbe(&functionConfig.Spec.LivenessProbe, p.Config.Kube.DefaultLivenessProbe)

	return nil
}

// GetFunctions will return deployed functions
func (p *Platform) GetFunctions(ctx context.Context, getFunctionsOptions *platform.GetFunctionsOptions) ([]platform.Function, error) {
	projectName, err := p.ResolveProjectNameFromLabelsStr(getFunctionsOptions.Labels)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	if err := p.EnsureProjectRead(ctx, projectName, &getFunctionsOptions.PermissionOptions); err != nil {
		return nil, errors.Wrap(err, "Failed to ensure project read permission")
	}

	functions, err := p.getter.Get(ctx, p.consumer, getFunctionsOptions)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get functions")
	}

	functions, err = p.FilterFunctionsByPermissions(ctx, &getFunctionsOptions.PermissionOptions, functions)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to filter functions by permissions")
	}

	p.EnrichFunctionsWithDeployLogStream(functions)

	if getFunctionsOptions.EnrichWithAPIGateways {
		if err = p.enrichFunctionsWithAPIGateways(ctx, functions, getFunctionsOptions.Namespace); err != nil {

			// relevant when upgrading nuclio from a version that didn't have api-gateways to one that has
			if !strings.Contains(errors.RootCause(err).Error(),
				"the server could not find the requested resource (get nuclioapigateways.nuclio.io)") {

				return nil, errors.Wrap(err, "Failed to enrich functions with API gateways")
			}

			p.Logger.DebugWithCtx(ctx, "Api-gateway crd isn't installed; skipping function api gateways enrichment",
				"err", err)
		}
	}

	return functions, nil
}

// UpdateFunction will update a previously deployed function
func (p *Platform) UpdateFunction(ctx context.Context, updateFunctionOptions *platform.UpdateFunctionOptions) error {
	return p.updater.Update(ctx, updateFunctionOptions)
}

// DeleteFunction will delete a previously deployed function
func (p *Platform) DeleteFunction(ctx context.Context, deleteFunctionOptions *platform.DeleteFunctionOptions) error {
	p.Logger.DebugWithCtx(ctx, "Deleting function",
		"functionConfig", deleteFunctionOptions.FunctionConfig)

	// pre delete validation
	functionToDelete, err := p.ValidateDeleteFunctionOptions(ctx, deleteFunctionOptions)
	if err != nil {
		return errors.Wrap(err, "Failed to validate function-deletion options")
	}

	// nothing to delete
	if functionToDelete == nil {
		return nil
	}

	if !deleteFunctionOptions.DeleteApiGateways {
		// user must clean api gateway before deleting the function
		if err := p.validateFunctionHasNoAPIGateways(ctx, deleteFunctionOptions); err != nil {
			return errors.Wrap(err, "Failed to validate that the function has no API gateways")
		}
	} else {

		apiGateways, err := p.getApiGateways(ctx,
			&platform.GetAPIGatewaysOptions{
				FunctionName: deleteFunctionOptions.FunctionConfig.Meta.Name,
				Namespace:    deleteFunctionOptions.FunctionConfig.Meta.Namespace,
			})
		if err != nil {
			return errors.Wrap(err, fmt.Sprintf("Failed to get API gateways for function %s",
				deleteFunctionOptions.FunctionConfig.Meta.Name))
		}
		deleteAPIGatewayOptions := &platform.DeleteAPIGatewayOptions{
			AuthSession: deleteFunctionOptions.AuthSession,
		}
		for _, apiGatewayInstance := range apiGateways {
			// check if there is any canary function in which this function is used
			// if there is one, we not allow deleting such functions
			if len(apiGatewayInstance.Spec.Upstreams) == 2 {
				return errors.New(fmt.Sprintf("Failed to delete function - it is used in canary api gateway - %s",
					apiGatewayInstance.Name))
			}
		}
		for _, apiGatewayInstance := range apiGateways {
			deleteAPIGatewayOptions.Meta = platform.APIGatewayMeta{
				Name:      apiGatewayInstance.Name,
				Namespace: apiGatewayInstance.Namespace,
			}
			if err := p.DeleteAPIGateway(ctx, deleteAPIGatewayOptions); err != nil {
				return errors.Wrap(err, fmt.Sprintf("Failed to delete api gateway %s associated with a function %s",
					apiGatewayInstance.Name, deleteFunctionOptions.FunctionConfig.Meta.Name))
			}
		}
	}

	return p.deleter.Delete(ctx, p.consumer, deleteFunctionOptions)
}

// RedeployFunction will redeploy a previously deployed function
func (p *Platform) RedeployFunction(ctx context.Context, redeployFunctionOptions *platform.RedeployFunctionOptions) error {

	// Check OPA permissions
	permissionOptions := redeployFunctionOptions.PermissionOptions
	permissionOptions.RaiseForbidden = true
	if _, err := p.QueryOPAFunctionRedeployPermissions(ctx,
		redeployFunctionOptions.FunctionMeta.Labels[common.NuclioResourceLabelKeyProjectName],
		redeployFunctionOptions.FunctionMeta.Name,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed authorizing OPA permissions for resource")
	}
	var state functionconfig.FunctionState

	switch redeployFunctionOptions.DesiredState {
	case functionconfig.FunctionStateScaledToZero:
		state = functionconfig.FunctionStateWaitingForScaleResourcesToZero
	default:
		// setting a different function state is not supported so we fallback to ready
		state = functionconfig.FunctionStateWaitingForResourceConfiguration
	}

	// update the function CRD state to waiting for resource configuration, so the controller will redeploy its resources
	if err := p.updater.UpdateState(ctx,
		redeployFunctionOptions.FunctionMeta.Name,
		redeployFunctionOptions.FunctionMeta.Namespace,
		redeployFunctionOptions.AuthConfig,
		state); err != nil {
		return errors.Wrap(err, "Failed to update function state")
	}
	return nil
}

func (p *Platform) GetDefaultProxyLogsSource() platform.ProxyLogsSource {
	return p.defaultProxySource
}

func (p *Platform) ProxyFunctionLogs(ctx context.Context,
	options interface{}) (io.ReadCloser, error) {
	switch typedOptions := options.(type) {
	case *platform.GetFunctionReplicaLogsStreamOptions:
		return p.consumer.KubeClientSet.StreamPodLogs(ctx, typedOptions.Namespace, typedOptions.Name, &v1.PodLogOptions{
			Container:    typedOptions.ContainerName,
			SinceSeconds: typedOptions.SinceSeconds,
			TailLines:    typedOptions.TailLines,
			Follow:       typedOptions.Follow,
		})
	case *platform.ProxyFunctionLogsOptions:
		switch typedOptions.Source {
		case platform.ProxyLogsSourceES:
			return p.elasticSearchClient.ProxyFunctionLogs(ctx, typedOptions)
		case platform.ProxyLogsSourceK8s:
			// TODO: add k8s proxy logs
			// for now just return an error and recommend using another API
			return nil, errors.New("K8s proxy logs not implemented, please use /logs/{replicaName} api")
		default:
			return nil, errors.New("Unknown logs source")
		}
	default:
		return nil, errors.New("Unsupported options type")
	}
}

func (p *Platform) GetFunctionActiveReplicaNames(ctx context.Context,
	function platform.Function, permissionOptions opaclient.PermissionOptions) ([]string, error) {

	functions, err := p.FilterFunctionsByPermissions(ctx, &permissionOptions, []platform.Function{function})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to filter functions by permissions")
	}
	if len(functions) == 0 {
		// Function was filtered out by permissions, return not found error
		return nil, nuclio.NewErrNotFound(fmt.Sprintf("Function not found - %s", function.GetConfig().Meta.Name))
	}

	pods, err := p.consumer.KubeClientSet.ListPods(ctx, function.GetConfig().Meta.Namespace, metav1.ListOptions{
		LabelSelector: common.CompileListFunctionPodsLabelSelector(function.GetConfig().Meta.Name),
	})

	if err != nil {
		return nil, errors.Wrap(err, "Failed to get function pods")
	}
	var names []string
	for _, pod := range pods.Items {
		names = append(names, pod.GetName())
	}
	return names, nil
}

func (p *Platform) GetFunctionAllReplicaNames(ctx context.Context, function platform.Function, permissionOptions opaclient.PermissionOptions, timeFilter *platform.TimeFilter) ([]string, error) {

	functions, err := p.FilterFunctionsByPermissions(ctx, &permissionOptions, []platform.Function{function})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to filter functions by permissions")
	}

	if len(functions) == 0 {
		// Function was filtered out by permissions, return not found error
		return nil, nuclio.NewErrNotFound(fmt.Sprintf("Function not found - %s", function.GetConfig().Meta.Name))
	}

	switch p.defaultProxySource {
	case platform.ProxyLogsSourceES:
		// project label may be absent on legacy functions - in that case the
		// project-name safety filter is simply skipped downstream
		projectName, err := function.GetConfig().GetProjectName()
		if err != nil {
			projectName = ""
		}

		return p.elasticSearchClient.GetFunctionReplicas(ctx, &logProxy.GetFunctionReplicaOptions{
			TimeFilter:   timeFilter,
			FunctionName: function.GetConfig().Meta.Name,
			ProjectName:  projectName,
		})
	default:
		return nil, nil
	}
}

func (p *Platform) GetFunctionReplicaContainers(ctx context.Context, functionConfig *functionconfig.Config, replicaName string) ([]string, error) {
	pod, err := p.consumer.KubeClientSet.GetPod(ctx, functionConfig.Meta.Namespace, replicaName)

	if err != nil {
		return nil, errors.Wrap(err, "Failed to get function pod")
	}
	var containerNames []string
	for _, container := range pod.Spec.Containers {
		containerNames = append(containerNames, container.Name)
	}
	return containerNames, nil
}

// GetName returns the platform name
func (p *Platform) GetName() string {
	return common.KubePlatformName
}

// CreateProject creates a new project
func (p *Platform) CreateProject(ctx context.Context, createProjectOptions *platform.CreateProjectOptions) error {

	// enrich
	if err := p.EnrichCreateProjectConfig(createProjectOptions); err != nil {
		return errors.Wrap(err, "Failed to enrich a project configuration")
	}

	permissionOptions := createProjectOptions.PermissionOptions
	permissionOptions.RaiseForbidden = true
	if err := p.checkProjectAuthorization(ctx,
		"",
		opaclient.ActionCreate,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize project creation")
	}

	// validate
	if err := p.ValidateProjectConfig(createProjectOptions.ProjectConfig); err != nil {
		return errors.Wrap(err, "Failed to validate a project configuration")
	}

	// create
	p.Logger.DebugWithCtx(ctx,
		"Creating project",
		"projectName", createProjectOptions.ProjectConfig.Meta.Name)
	createdProject, err := p.projectsClient.Create(ctx, createProjectOptions)
	if err != nil {
		return errors.Wrap(err, "Failed to create project")
	}

	// ensure project permissions are populated in OPA
	if err := common.RetryUntilSuccessful(abstract.OPAPermissionPropagationWindow,
		abstract.OPAPermissionPropagationInterval,
		func() bool {
			if err := p.EnsureProjectRead(ctx, createProjectOptions.ProjectConfig.Meta.Name, &createProjectOptions.PermissionOptions); err != nil {
				return false
			}
			return true
		}); err != nil {
		return errors.Wrap(err, "Failed to ensure project permissions are populated in OPA")
	}

	// adding to cache for 30 seconds, allowing
	p.projectsCache.Set(
		p.getProjectCacheKey(
			createProjectOptions.ProjectConfig.Meta,
			createProjectOptions.ProjectConfig.Spec.Owner,
		),
		createdProject,
		time.Second*30)

	return nil
}

// UpdateProject updates an existing project
func (p *Platform) UpdateProject(ctx context.Context, updateProjectOptions *platform.UpdateProjectOptions) error {

	if err := p.checkProjectAuthorization(ctx,
		updateProjectOptions.ProjectConfig.Meta.Name,
		opaclient.ActionUpdate,
		&updateProjectOptions.PermissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize project update")
	}

	if err := p.ValidateProjectConfig(&updateProjectOptions.ProjectConfig); err != nil {
		return nuclio.WrapErrBadRequest(err)
	}

	if _, err := p.projectsClient.Update(ctx, updateProjectOptions); err != nil {
		return errors.Wrap(err, "Failed to update project")
	}

	return nil
}

// DeleteProject will delete a previously existing project
func (p *Platform) DeleteProject(ctx context.Context, deleteProjectOptions *platform.DeleteProjectOptions) error {

	// enrich to protect test flows where auth session is nil
	if deleteProjectOptions.AuthSession == nil {
		deleteProjectOptions.AuthSession = &nop.Session{}
	}

	if err := p.checkProjectAuthorization(ctx,
		deleteProjectOptions.Meta.Name,
		opaclient.ActionDelete,
		&deleteProjectOptions.PermissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize project deletion")
	}

	if err := p.ValidateDeleteProjectOptions(ctx, deleteProjectOptions); err != nil {
		return errors.Wrap(err, "Failed to validate delete project options")
	}

	// check only, do not delete
	if deleteProjectOptions.Strategy == platform.DeleteProjectStrategyCheck {
		p.Logger.DebugWithCtx(ctx,
			"Project is ready for deletion",
			"projectMeta", deleteProjectOptions.Meta)
		return nil
	}

	p.Logger.DebugWithCtx(ctx,
		"Deleting project",
		"projectMeta", deleteProjectOptions.Meta)
	if err := p.projectsClient.Delete(ctx, deleteProjectOptions); err != nil {
		// if the project delete was sent to the leader, that's not an actual error
		if errors.Is(err, platform.ErrSuccessfulDeleteProjectLeader) {
			return nil
		}

		return errors.Wrap(err, "Failed to delete project")
	}

	if deleteProjectOptions.WaitForResourcesDeletionCompletion {
		if err := p.WaitForProjectResourcesDeletion(ctx,
			&deleteProjectOptions.Meta,
			deleteProjectOptions.WaitForResourcesDeletionCompletionDuration); err != nil {
			return errors.Wrap(err, "Failed waiting for project resources deletion")
		}
	}

	// cache revocation
	p.projectsCache.Delete(p.getProjectCacheKey(deleteProjectOptions.Meta,
		deleteProjectOptions.AuthSession.GetUsername()))
	return nil
}

// GetProjects will list existing projects
func (p *Platform) GetProjects(ctx context.Context,
	getProjectsOptions *platform.GetProjectsOptions) ([]platform.Project, error) {

	// enrich to protect test flows where auth session is nil
	if getProjectsOptions.AuthSession == nil {
		getProjectsOptions.AuthSession = &nop.Session{}
	}

	projects, err := p.projectsClient.Get(ctx, getProjectsOptions)
	if err != nil {
		return nil, errors.Wrap(err, "Failed getting projects")
	}

	filteredProjectList, err := p.FilterProjectsByPermissions(
		ctx,
		&getProjectsOptions.PermissionOptions,
		projects)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to filter projects by permission")
	}

	// tl;dr simply bypass opa manifest authorization
	// iterate over the original retrieved project list
	// if has been recently cached, re-add to filtered project list
	// this is done to avoid cases where
	// 1. project is being created by leader
	// 2. opa manifest distribution did not occur yet
	// 3. user GET on his recently added project
	for _, projectInstance := range projects {
		if _, exist := p.projectsCache.Get(
			p.getProjectCacheKey(
				projectInstance.GetConfig().Meta,
				getProjectsOptions.AuthSession.GetUsername(),
			),
		); exist {
			var found bool
			for _, filteredProject := range filteredProjectList {
				if filteredProject.GetConfig().Meta.IsEqual(projectInstance.GetConfig().Meta) {
					found = true
					break
				}
			}

			// re-add project instance to filtered out as it has been cached
			if !found {
				p.Logger.DebugWithCtx(ctx,
					"Project is read from cache",
					"projectName", projectInstance.GetConfig().Meta.Name)
				filteredProjectList = append(filteredProjectList, projectInstance)
			}
		}
	}

	return filteredProjectList, nil
}

// Follower operations delegate straight to p.projectsClient, bypassing the OPA checks and
// leader-evaluation routing that CreateProject/UpdateProject/DeleteProject run above — the
// /follower/projects/* dashboard resource is SA-gated and each operation validates itself.
// When no leader is configured, or the configured leader isn't Oris, this resolves to
// platform.ErrUnsupportedMethod.

// PrepareCreateProject delegates to p.projectsClient.PrepareCreate.
func (p *Platform) PrepareCreateProject(ctx context.Context,
	options *platform.PrepareCreateProjectOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.PrepareCreate(ctx, options)
}

// CommitCreateProject delegates to p.projectsClient.CommitCreate.
func (p *Platform) CommitCreateProject(ctx context.Context,
	options *platform.CommitCreateProjectOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.CommitCreate(ctx, options)
}

// CommitUpdateProject delegates to p.projectsClient.CommitUpdate.
func (p *Platform) CommitUpdateProject(ctx context.Context,
	options *platform.CommitUpdateProjectOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.CommitUpdate(ctx, options)
}

// PrepareDeleteProject delegates to p.projectsClient.PrepareDelete.
func (p *Platform) PrepareDeleteProject(ctx context.Context,
	options *platform.PrepareDeleteProjectOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.PrepareDelete(ctx, options)
}

// CommitDeleteProject delegates to p.projectsClient.CommitDelete.
func (p *Platform) CommitDeleteProject(ctx context.Context,
	options *platform.CommitDeleteProjectOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.CommitDelete(ctx, options)
}

// ListProjectStates delegates to p.projectsClient.List.
func (p *Platform) ListProjectStates(ctx context.Context,
	options *platform.ListProjectStatesOptions) (*platform.Project2PCStatesPage, error) {
	return p.projectsClient.List(ctx, options)
}

// GetProjectState delegates to p.projectsClient.GetState.
func (p *Platform) GetProjectState(ctx context.Context,
	options *platform.GetProjectStateOptions) (*platform.Project2PCState, error) {
	return p.projectsClient.GetState(ctx, options)
}

// GetProjectTrustedIssuers returns the names of the project's trusted issuers, which are the keys of the
// project's issuer ConfigMap
func (p *Platform) GetProjectTrustedIssuers(ctx context.Context,
	options *platform.GetProjectTrustedIssuersOptions) ([]string, error) {

	// picking an issuer is part of deploying a function, so whoever may create a function in the project may list them
	if _, err := p.QueryOPAFunctionPermissions(ctx,
		options.Meta.Name,
		"",
		opaclient.ActionCreate,
		&options.PermissionOptions); err != nil {
		return nil, errors.Wrap(err, "Failed to authorize listing trusted issuers")
	}

	configMapName := auth.IssuerConfigMapName(p.Config.Authentication.GetIssuerConfigMapPrefix(), options.Meta.Name)
	configMap, err := p.consumer.KubeClientSet.GetConfigMap(ctx, options.Meta.Namespace, configMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []string{}, nil
		}
		return nil, errors.Wrapf(err, "Failed to get issuer ConfigMap: %s", configMapName)
	}

	issuers := make([]string, 0, len(configMap.Data))
	for issuerName := range configMap.Data {
		issuers = append(issuers, issuerName)
	}
	sort.Strings(issuers)

	return issuers, nil
}

// CreateAPIGateway creates and deploys a new api gateway
func (p *Platform) CreateAPIGateway(ctx context.Context,
	createAPIGatewayOptions *platform.CreateAPIGatewayOptions) error {
	newAPIGateway := &nuclioio.NuclioAPIGateway{}

	// enrich
	p.enrichAPIGatewayConfig(ctx, createAPIGatewayOptions.APIGatewayConfig, nil)

	// check OPA permissions
	permissionOptions := createAPIGatewayOptions.PermissionOptions
	if _, err := p.QueryOPAAPIGatewayPermissions(ctx,
		createAPIGatewayOptions.APIGatewayConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName],
		createAPIGatewayOptions.APIGatewayConfig.Meta.Name,
		opaclient.ActionCreate,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize API gateway creation")
	}

	// validate
	if err := p.validateAPIGatewayConfig(ctx,
		createAPIGatewayOptions.APIGatewayConfig,
		createAPIGatewayOptions.ValidateFunctionsExistence,
		nil,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to validate and enrich an API gateway")
	}

	// scrub api gateway config
	if p.GetConfig().SensitiveFields.MaskSensitiveFields {
		scrubbedConfig, err := p.apiGatewayScrubber.ScrubAPIGatewayConfig(ctx, createAPIGatewayOptions.APIGatewayConfig)
		if err != nil {
			return errors.Wrap(err, "Failed to scrub api gateway config")
		}
		createAPIGatewayOptions.APIGatewayConfig = scrubbedConfig
	}

	p.platformAPIGatewayToAPIGateway(createAPIGatewayOptions.APIGatewayConfig, newAPIGateway)

	// created while function-level authentication is already on, so there is nothing to migrate on it
	newAPIGateway.Labels = p.stampMigratedToFunctionAuthentication(newAPIGateway.Labels)

	// set api gateway state to "waitingForProvisioning", so the controller will know to create/update this resource
	newAPIGateway.Status.State = platform.APIGatewayStateWaitingForProvisioning

	// create
	if _, err := p.consumer.NuclioClientSet.CreateNuclioAPIGateway(ctx, newAPIGateway.Namespace, newAPIGateway); err != nil {
		return errors.Wrap(err, "Failed to create an API gateway")
	}

	return nil
}

// UpdateAPIGateway will update a previously existing api gateway
func (p *Platform) UpdateAPIGateway(ctx context.Context, updateAPIGatewayOptions *platform.UpdateAPIGatewayOptions) error {
	// get existing api gateway
	apiGateway, err := p.consumer.NuclioClientSet.GetNuclioAPIGateway(ctx,
		updateAPIGatewayOptions.APIGatewayConfig.Meta.Namespace,
		updateAPIGatewayOptions.APIGatewayConfig.Meta.Name)
	if err != nil {
		return errors.Wrap(err, "Failed to get api gateway to update")
	}

	if err := p.checkNotMigratedToFunctionAuthentication("Api gateway",
		apiGateway.Name,
		apiGateway.Labels); err != nil {
		return err
	}

	projectName := apiGateway.Labels[common.NuclioResourceLabelKeyProjectName]

	// check OPA permissions
	permissionOptions := updateAPIGatewayOptions.PermissionOptions
	if _, err := p.QueryOPAAPIGatewayPermissions(ctx,
		projectName,
		apiGateway.Name,
		opaclient.ActionUpdate,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize API gateway update")
	}

	// restore existing config
	apiGatewayConfig := &platform.APIGatewayConfig{
		Meta: platform.APIGatewayMeta{
			Namespace:   apiGateway.Namespace,
			Name:        apiGateway.Name,
			Labels:      apiGateway.Labels,
			Annotations: apiGateway.Annotations,
		},
		Spec: apiGateway.Spec,
	}
	var restoredAPIGatewayConfig *platform.APIGatewayConfig
	if scrubbed, err := p.apiGatewayScrubber.HasScrubbedConfig(apiGatewayConfig, platform.GetAPIGatewaySensitiveField()); err == nil && scrubbed {
		if restoredAPIGatewayConfig, err = p.apiGatewayScrubber.RestoreAPIGatewayConfig(ctx, apiGatewayConfig); err != nil {
			return errors.Wrap(err, "Failed to scrub api gateway config")
		} else if err != nil {
			return errors.Wrap(err, "Failed to check if api gateway config is scrubbed")
		}
		apiGateway.Spec = restoredAPIGatewayConfig.Spec
		apiGateway.Labels = restoredAPIGatewayConfig.Meta.Labels
		apiGateway.Annotations = restoredAPIGatewayConfig.Meta.Annotations
	}

	// enrich
	p.enrichAPIGatewayConfig(ctx, updateAPIGatewayOptions.APIGatewayConfig, apiGateway)

	// validate
	if err := p.validateAPIGatewayConfig(ctx,
		updateAPIGatewayOptions.APIGatewayConfig,
		updateAPIGatewayOptions.ValidateFunctionsExistence,
		apiGateway,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to validate api gateway")
	}
	// scrub api gateway config
	if p.GetConfig().SensitiveFields.MaskSensitiveFields {
		scrubbedConfig, err := p.apiGatewayScrubber.ScrubAPIGatewayConfig(ctx, updateAPIGatewayOptions.APIGatewayConfig)
		if err != nil {
			return errors.Wrap(err, "Failed to scrub api gateway config")
		}
		updateAPIGatewayOptions.APIGatewayConfig = scrubbedConfig
	}

	apiGateway.Annotations = updateAPIGatewayOptions.APIGatewayConfig.Meta.Annotations

	// the request replaces the whole label map. Migration labels are internal bookkeeping, not part of the
	// client-facing API, so they must be kept regardless of the labels the client sent
	apiGateway.Labels = preserveMigrationLabel(updateAPIGatewayOptions.APIGatewayConfig.Meta.Labels,
		apiGateway.Labels)
	apiGateway.Spec = updateAPIGatewayOptions.APIGatewayConfig.Spec

	// set api gateway state to "waitingForProvisioning", so the controller will know to create/update this resource
	apiGateway.Status.State = platform.APIGatewayStateWaitingForProvisioning

	// update
	if _, err := p.consumer.NuclioClientSet.UpdateNuclioAPIGateway(ctx,
		updateAPIGatewayOptions.APIGatewayConfig.Meta.Namespace,
		apiGateway); err != nil {
		return errors.Wrap(err, "Failed to update an api gateway")
	}

	return nil
}

// DeleteAPIGateway will delete a previously existing api gateway
func (p *Platform) DeleteAPIGateway(ctx context.Context, deleteAPIGatewayOptions *platform.DeleteAPIGatewayOptions) error {

	// validate
	if err := p.validateAPIGatewayMeta(&deleteAPIGatewayOptions.Meta); err != nil {
		return errors.Wrap(err, "Failed to validate an API gateway's metadata")
	}

	// get existing api gateway to resolve project name for OPA check
	apiGatewayToDelete, err := p.consumer.NuclioClientSet.GetNuclioAPIGateway(ctx,
		deleteAPIGatewayOptions.Meta.Namespace,
		deleteAPIGatewayOptions.Meta.Name)
	if err != nil {
		return errors.Wrap(err, "Failed to get API gateway to delete")
	}

	projectName := apiGatewayToDelete.Labels[common.NuclioResourceLabelKeyProjectName]

	// check OPA permissions
	permissionOptions := deleteAPIGatewayOptions.PermissionOptions
	if _, err := p.QueryOPAAPIGatewayPermissions(ctx,
		projectName,
		deleteAPIGatewayOptions.Meta.Name,
		opaclient.ActionDelete,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed to authorize API gateway deletion")
	}

	p.Logger.DebugWithCtx(ctx, "Deleting api gateway", "name", deleteAPIGatewayOptions.Meta.Name)

	// delete
	if err := p.consumer.NuclioClientSet.DeleteNuclioAPIGateway(ctx,
		deleteAPIGatewayOptions.Meta.Namespace,
		deleteAPIGatewayOptions.Meta.Name,
		metav1.DeleteOptions{}); err != nil {

		return errors.Wrapf(err,
			"Failed to delete API gateway %s from namespace %s",
			deleteAPIGatewayOptions.Meta.Name,
			deleteAPIGatewayOptions.Meta.Namespace)
	}

	return nil
}

// GetAPIGateways will list existing api gateways
func (p *Platform) GetAPIGateways(ctx context.Context, getAPIGatewaysOptions *platform.GetAPIGatewaysOptions) ([]platform.APIGateway, error) {
	var platformAPIGateways []platform.APIGateway
	var apiGateways []nuclioio.NuclioAPIGateway
	var err error

	// if identifier specified, we need to get a single NuclioAPIGateway
	if getAPIGatewaysOptions.Name != "" {

		// get specific NuclioAPIGateway CR
		apiGateway, err := p.consumer.NuclioClientSet.GetNuclioAPIGateway(ctx,
			getAPIGatewaysOptions.Namespace,
			getAPIGatewaysOptions.Name)
		if err != nil {

			// if we didn't find the NuclioAPIGateway, return an empty slice
			if apierrors.IsNotFound(err) {
				return platformAPIGateways, nil
			}

			return nil, errors.Wrap(err, "Failed to get an API gateway")
		}

		apiGateways = append(apiGateways, *apiGateway)

	} else {
		apiGateways, err = p.getApiGateways(ctx, getAPIGatewaysOptions)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to list API gateways")
		}
	}

	// convert []nuclioio.NuclioAPIGateway -> NuclioAPIGateway
	for apiGatewayInstanceIndex := 0; apiGatewayInstanceIndex < len(apiGateways); apiGatewayInstanceIndex++ {
		apiGatewayInstance := apiGateways[apiGatewayInstanceIndex]

		newAPIGateway, err := platform.NewAbstractAPIGateway(p.Logger,
			p,
			platform.APIGatewayConfig{
				Meta: platform.APIGatewayMeta{
					Name:              apiGatewayInstance.Name,
					Namespace:         apiGatewayInstance.Namespace,
					Labels:            apiGatewayInstance.Labels,
					Annotations:       apiGatewayInstance.Annotations,
					CreationTimestamp: &apiGatewayInstance.CreationTimestamp,
				},
				Spec:   apiGatewayInstance.Spec,
				Status: apiGatewayInstance.Status,
			})
		if err != nil {
			return nil, err
		}

		platformAPIGateways = append(platformAPIGateways, newAPIGateway)
	}

	return p.FilterAPIGatewaysByPermissions(ctx,
		&getAPIGatewaysOptions.PermissionOptions,
		platformAPIGateways)
}

// CreateFunctionEvent will create a new function event that can later be used as a template from
// which to invoke functions
func (p *Platform) CreateFunctionEvent(ctx context.Context, createFunctionEventOptions *platform.CreateFunctionEventOptions) error {

	if err := p.EnrichFunctionEvent(ctx, &createFunctionEventOptions.FunctionEventConfig); err != nil {
		return errors.Wrap(err, "Failed to enrich function event")
	}

	newFunctionEvent := nuclioio.NuclioFunctionEvent{}
	p.platformFunctionEventToFunctionEvent(&createFunctionEventOptions.FunctionEventConfig, &newFunctionEvent)

	projectName := newFunctionEvent.Labels[common.NuclioResourceLabelKeyProjectName]
	functionName := newFunctionEvent.Labels[common.NuclioResourceLabelKeyFunctionName]

	// Check OPA permissions
	permissionOptions := createFunctionEventOptions.PermissionOptions
	permissionOptions.RaiseForbidden = true
	if _, err := p.QueryOPAFunctionEventPermissions(ctx,
		projectName,
		functionName,
		newFunctionEvent.Name,
		opaclient.ActionCreate,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed authorizing OPA permissions for resource")
	}

	if _, err := p.consumer.NuclioClientSet.CreateNuclioFunctionEvent(ctx,
		createFunctionEventOptions.FunctionEventConfig.Meta.Namespace,
		&newFunctionEvent); err != nil {
		return errors.Wrap(err, "Failed to create a function event")
	}
	return nil
}

// UpdateFunctionEvent will update a previously existing function event
func (p *Platform) UpdateFunctionEvent(ctx context.Context, updateFunctionEventOptions *platform.UpdateFunctionEventOptions) error {
	updatedFunctionEvent := nuclioio.NuclioFunctionEvent{}
	p.platformFunctionEventToFunctionEvent(&updateFunctionEventOptions.FunctionEventConfig, &updatedFunctionEvent)

	functionEvent, err := p.consumer.NuclioClientSet.GetNuclioFunctionEvent(ctx,
		updateFunctionEventOptions.FunctionEventConfig.Meta.Namespace,
		updateFunctionEventOptions.FunctionEventConfig.Meta.Name)
	if err != nil {
		return errors.Wrap(err, "Failed to get a function event")
	}

	if err := p.EnrichFunctionEvent(ctx, &updateFunctionEventOptions.FunctionEventConfig); err != nil {
		return errors.Wrap(err, "Failed to enrich function event")
	}

	functionName := functionEvent.Labels[common.NuclioResourceLabelKeyFunctionName]
	projectName := functionEvent.Labels[common.NuclioResourceLabelKeyProjectName]

	// Check OPA permissions
	permissionOptions := updateFunctionEventOptions.PermissionOptions
	permissionOptions.RaiseForbidden = true
	if _, err := p.QueryOPAFunctionEventPermissions(ctx,
		projectName,
		functionName,
		functionEvent.Name,
		opaclient.ActionUpdate,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed authorizing OPA permissions for resource")
	}

	functionEvent.Spec = updatedFunctionEvent.Spec
	functionEvent.Annotations = updatedFunctionEvent.Annotations
	functionEvent.Labels = updatedFunctionEvent.Labels

	if _, err := p.consumer.NuclioClientSet.UpdateNuclioFunctionEvent(ctx,
		updateFunctionEventOptions.FunctionEventConfig.Meta.Namespace,
		functionEvent); err != nil {
		return errors.Wrap(err, "Failed to update a function event")
	}

	return nil
}

// DeleteFunctionEvent will delete a previously existing function event
func (p *Platform) DeleteFunctionEvent(ctx context.Context, deleteFunctionEventOptions *platform.DeleteFunctionEventOptions) error {
	functionEventToDelete, err := p.consumer.NuclioClientSet.GetNuclioFunctionEvent(ctx,
		deleteFunctionEventOptions.Meta.Namespace,
		deleteFunctionEventOptions.Meta.Name)
	if err != nil {
		return errors.Wrap(err, "Failed to get a function event")
	}

	functionName := functionEventToDelete.Labels[common.NuclioResourceLabelKeyFunctionName]
	projectName := functionEventToDelete.Labels[common.NuclioResourceLabelKeyProjectName]

	// Check OPA permissions
	permissionOptions := deleteFunctionEventOptions.PermissionOptions
	permissionOptions.RaiseForbidden = true
	if _, err := p.QueryOPAFunctionEventPermissions(ctx,
		projectName,
		functionName,
		functionEventToDelete.Name,
		opaclient.ActionDelete,
		&permissionOptions); err != nil {
		return errors.Wrap(err, "Failed authorizing OPA permissions for resource")
	}

	if err := p.consumer.NuclioClientSet.DeleteNuclioFunctionEvent(ctx,
		deleteFunctionEventOptions.Meta.Namespace,
		deleteFunctionEventOptions.Meta.Name,
		metav1.DeleteOptions{}); err != nil {
		return errors.Wrapf(err,
			"Failed to delete function event %s from namespace %s",
			deleteFunctionEventOptions.Meta.Name,
			deleteFunctionEventOptions.Meta.Namespace)
	}

	return nil
}

// GetFunctionEvents will list existing function events
func (p *Platform) GetFunctionEvents(ctx context.Context, getFunctionEventsOptions *platform.GetFunctionEventsOptions) ([]platform.FunctionEvent, error) {
	var platformFunctionEvents []platform.FunctionEvent
	var functionEvents []nuclioio.NuclioFunctionEvent

	// if identifier specified, we need to get a single function event
	if getFunctionEventsOptions.Meta.Name != "" {

		// get specific function event CR
		functionEvent, err := p.consumer.NuclioClientSet.GetNuclioFunctionEvent(ctx,
			getFunctionEventsOptions.Meta.Namespace,
			getFunctionEventsOptions.Meta.Name)

		if err != nil {

			// if we didn't find the function event, return an empty slice
			if apierrors.IsNotFound(err) {
				return platformFunctionEvents, nil
			}

			return nil, errors.Wrap(err, "Failed to get a function event")
		}

		functionEvents = append(functionEvents, *functionEvent)

	} else {
		var labelSelector string
		functionName := getFunctionEventsOptions.Meta.Labels[common.NuclioResourceLabelKeyFunctionName]

		// if function name specified, supply it
		if functionName != "" {
			labelSelector = fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName)
		} else if len(getFunctionEventsOptions.FunctionNames) > 0 {
			encodedFunctionNames := strings.Join(getFunctionEventsOptions.FunctionNames, ",")
			labelSelector = fmt.Sprintf("%s in (%s)",
				common.NuclioResourceLabelKeyFunctionName,
				encodedFunctionNames)
		}

		functionEventInstanceList, err := p.consumer.NuclioClientSet.ListNuclioFunctionEvents(ctx,
			getFunctionEventsOptions.Meta.Namespace,
			metav1.ListOptions{LabelSelector: labelSelector})

		if err != nil {
			return nil, errors.Wrap(err, "Failed to list function events")
		}

		// convert []NuclioFunctionEvent to []*NuclioFunctionEvent
		functionEvents = functionEventInstanceList.Items
	}

	// convert []nuclioio.NuclioFunctionEvent -> []platform.FunctionEvent
	for functionEventInstanceIndex := 0; functionEventInstanceIndex < len(functionEvents); functionEventInstanceIndex++ {
		functionEventInstance := functionEvents[functionEventInstanceIndex]
		newFunctionEvent, err := platform.NewAbstractFunctionEvent(p.Logger,
			p,
			platform.FunctionEventConfig{
				Meta: platform.FunctionEventMeta{
					Name:        functionEventInstance.Name,
					Namespace:   functionEventInstance.Namespace,
					Labels:      functionEventInstance.Labels,
					Annotations: functionEventInstance.Annotations,
				},
				Spec: functionEventInstance.Spec,
			})
		if err != nil {
			return nil, err
		}
		platformFunctionEvents = append(platformFunctionEvents, newFunctionEvent)
	}

	return p.FilterFunctionEventsByPermissions(ctx,
		&getFunctionEventsOptions.PermissionOptions,
		platformFunctionEvents)
}

// GetExternalIPAddresses returns the external IP addresses invocations will use.
// These addresses are either set through SetExternalIPAddresses or automatically discovered
func (p *Platform) GetExternalIPAddresses() ([]string, error) {

	// check if parent has addresses
	externalIPAddress, err := p.Platform.GetExternalIPAddresses()
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get external IP addresses from parent")
	}

	// if the parent has something, use that
	if len(externalIPAddress) != 0 {
		return externalIPAddress, nil
	}

	// try to take from kube host as configured
	kubeURL, err := url.Parse(p.consumer.KubeHost)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to parse kube host")
	}

	if kubeURL.Host != "" {
		return []string{
			strings.Split(kubeURL.Host, ":")[0],
		}, nil
	}

	// return an empty string to maintain backwards compatibility
	return []string{""}, nil
}

// GetNamespaces returns all the namespaces in the platform
func (p *Platform) GetNamespaces(ctx context.Context) ([]string, error) {
	if len(p.Config.ManagedNamespaces) > 0 {
		return p.Config.ManagedNamespaces, nil
	}

	namespaces, err := p.consumer.KubeClientSet.ListNamespaces(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {

			// if we're not allowed to list namespaces (e.g.: when nuclio is namespaced), return our
			// default namespace (aka the namespace we're running in)
			return []string{common.ResolveDefaultNamespace(p.DefaultNamespace)}, nil
		}
		return nil, errors.Wrap(err, "Failed to list namespaces")
	}

	var namespaceNames []string

	// put default namespace first in namespace list
	namespaceNames = append(namespaceNames, p.DefaultNamespace)

	for _, namespace := range namespaces.Items {
		if namespace.Name != p.DefaultNamespace {
			namespaceNames = append(namespaceNames, namespace.Name)
		}
	}

	return namespaceNames, nil
}

func (p *Platform) GetFunctionScrubber() *functionconfig.Scrubber {
	if p.FunctionScrubber == nil {
		p.FunctionScrubber = functionconfig.NewScrubber(p.Logger,
			p.GetConfig().SensitiveFields.CompileSensitiveFieldsRegex(),
			p.consumer.KubeClientSet,
		)
		return p.FunctionScrubber
	}
	if p.FunctionScrubber.KubeClientSet == nil {
		p.FunctionScrubber.KubeClientSet = p.consumer.KubeClientSet
	}
	return p.FunctionScrubber
}

func (p *Platform) GetAPIGatewayScrubber() *platform.APIGatewayScrubber {
	if p.apiGatewayScrubber == nil {
		p.apiGatewayScrubber = platform.NewAPIGatewayScrubber(p.Logger, platform.GetAPIGatewaySensitiveField(),
			p.consumer.KubeClientSet)
		return p.apiGatewayScrubber
	}
	if p.apiGatewayScrubber.KubeClientSet == nil {
		p.apiGatewayScrubber.KubeClientSet = p.consumer.KubeClientSet
	}
	return p.apiGatewayScrubber
}

func (p *Platform) GetDefaultInvokeIPAddresses() ([]string, error) {
	return []string{}, nil
}

func (p *Platform) GetScaleToZeroConfiguration() *platformconfig.ScaleToZero {
	return &p.Config.ScaleToZero
}

func (p *Platform) GetAllowedAuthenticationModes() []string {
	if p.IsFunctionAuthenticationEnabled() {
		return p.Config.Authentication.GetAllowedFunctionAuthenticationModes()
	}

	// When function-level auth is disabled, fall back to the ingress-level allowed modes so that
	// existing API-gateway / ingress auth configuration continues to be honored without change.
	allowedAuthenticationModes := []string{string(auth.AuthenticationModeNone), string(auth.AuthenticationModeBasicAuth)}
	if len(p.Config.IngressConfig.AllowedAuthenticationModes) > 0 {
		allowedAuthenticationModes = p.Config.IngressConfig.AllowedAuthenticationModes
	}
	return allowedAuthenticationModes
}

func (p *Platform) SaveFunctionDeployLogs(ctx context.Context, functionName, namespace string) error {
	functions, err := p.GetFunctions(ctx, &platform.GetFunctionsOptions{
		Name:      functionName,
		Namespace: namespace,
	})
	if err != nil || len(functions) == 0 {
		return errors.Wrap(err, "Failed to get existing functions")
	}

	// enrich with build logs
	p.EnrichFunctionsWithDeployLogStream(functions)

	function := functions[0]

	return p.updater.Update(ctx, &platform.UpdateFunctionOptions{
		FunctionMeta:   &function.GetConfig().Meta,
		FunctionStatus: function.GetStatus(),
	})
}

func (p *Platform) ValidateFunctionConfig(ctx context.Context, functionConfig *functionconfig.Config) error {
	if err := p.Platform.ValidateFunctionConfig(ctx, functionConfig); err != nil {
		return err
	}

	if err := p.validateCronTriggers(functionConfig); err != nil {
		return errors.Wrap(err, "Cron triggers validation failed")
	}

	if err := p.validateServiceType(functionConfig); err != nil {
		return errors.Wrap(err, "Service type validation failed")
	}

	if err := p.validateExternalAuthenticationIssuer(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "External authentication issuer validation failed")
	}

	if err := p.validateServiceAccount(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "Service account validation failed")
	}

	if err := p.validateSecretsAllowed(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "Secrets validation failed")
	}

	if err := p.validateInitContainersSpec(functionConfig); err != nil {
		return errors.Wrap(err, "Init containers validation failed")
	}
	if err := p.validateSidecarSpec(functionConfig); err != nil {
		return errors.Wrap(err, "Sidecar validation failed")
	}

	if err := p.validateProbeSpec(functionConfig.Spec.ReadinessProbe); err != nil {
		return errors.Wrap(err, "Readiness probe validation failed")
	}

	if err := p.validateProbeSpec(functionConfig.Spec.LivenessProbe); err != nil {
		return errors.Wrap(err, "Liveness probe validation failed")
	}

	if err := p.validateCronTriggersServiceAccount(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "Cron triggers service account validation failed")
	}

	return p.validateFunctionIngresses(ctx, functionConfig)
}

// InitializeContainerBuilder initializes the container builder, if not already initialized
func (p *Platform) InitializeContainerBuilder() error {

	// if container builder is already initialized, return
	if p.ContainerBuilder != nil {
		return nil
	}

	var err error

	containerBuilderConfiguration := p.GetConfig().ContainerBuilderConfiguration

	// create container builder
	switch containerBuilderConfiguration.Kind {
	case containerimagebuilderpusher.KanikoKind:
		p.ContainerBuilder, err = containerimagebuilderpusher.NewKaniko(p.Logger,
			p.consumer.KubeClientSet, containerBuilderConfiguration)
		if err != nil {
			return errors.Wrap(err, "Failed to create a kaniko builder")
		}
	case containerimagebuilderpusher.BuildahKind:
		p.ContainerBuilder, err = containerimagebuilderpusher.NewBuildah(p.Logger,
			p.consumer.KubeClientSet, containerBuilderConfiguration)
		if err != nil {
			return errors.Wrap(err, "Failed to create a buildah builder")
		}
	default:

		// Default container image builder
		p.ContainerBuilder, err = containerimagebuilderpusher.NewDocker(p.Logger,
			containerBuilderConfiguration)
		if err != nil {
			return errors.Wrap(err, "Failed to create a Docker builder")
		}
	}

	return nil
}

func (p *Platform) generateFunctionToAPIGatewaysMapping(ctx context.Context, namespace string) (map[string][]string, error) {
	functionToAPIGateways := map[string][]string{}

	// get all api gateways in the namespace
	apiGateways, err := p.consumer.NuclioClientSet.ListNuclioAPIGateways(ctx, namespace, metav1.ListOptions{})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to list API gateways")
	}

	// iterate over all api gateways
	for _, apiGateway := range apiGateways.Items {

		// iterate over all upstreams(functions) of the api gateway
		for _, upstream := range apiGateway.Spec.Upstreams {

			// append the current api gateway to the function's api gateways list
			functionToAPIGateways[upstream.NuclioFunction.Name] =
				append(functionToAPIGateways[upstream.NuclioFunction.Name], apiGateway.Name)
		}
	}

	return functionToAPIGateways, nil
}

func (p *Platform) getApiGateways(ctx context.Context, getAPIGatewaysOptions *platform.GetAPIGatewaysOptions) ([]nuclioio.NuclioAPIGateway, error) {

	apiGateways, err := p.consumer.NuclioClientSet.ListNuclioAPIGateways(ctx,
		getAPIGatewaysOptions.Namespace,
		metav1.ListOptions{LabelSelector: getAPIGatewaysOptions.Labels})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to list API gateways")
	}
	if getAPIGatewaysOptions.FunctionName == "" {
		return apiGateways.Items, nil
	}
	var functionsApiGateways []nuclioio.NuclioAPIGateway
	for _, apiGateway := range apiGateways.Items {
		for _, upstream := range apiGateway.Spec.Upstreams {

			if upstream.NuclioFunction.Name == getAPIGatewaysOptions.FunctionName {
				functionsApiGateways = append(functionsApiGateways, apiGateway)
				break
			}
		}
	}
	return functionsApiGateways, nil
}

func (p *Platform) enrichFunctionsWithAPIGateways(ctx context.Context, functions []platform.Function, namespace string) error {
	var err error
	var functionToAPIGateways map[string][]string

	// no functions to enrich
	if len(functions) == 0 {
		return nil
	}

	// generate function to api gateways mapping
	if functionToAPIGateways, err = p.generateFunctionToAPIGatewaysMapping(ctx, namespace); err != nil {
		return errors.Wrap(err, "Failed to get a function to API-gateways mapping")
	}

	// set the api gateways list for every function according to the mapping above
	for _, function := range functions {
		function.GetStatus().APIGateways = functionToAPIGateways[function.GetConfig().Meta.Name]
	}

	return nil
}

// enrichFunctionPreemptionSpec - Enriches function pod with the below described spec. if no platformConfiguration related
// configuration is given, do nothing.
//
//		`Allow` 	- Adds Tolerations / GPU Tolerations if taints were given. otherwise, assume pods can be scheduled on preemptible nodes.
//	               > Purges any `affinity` / `anti-affinity` preemption related configuration
//		`Constrain` - Uses node-affinity to make sure pods are assigned using OR on the given node label selectors.
//	               > Uses `Allow` configuration as well.
//	               > Purges any `anti-affinity` preemption related configuration
//		`Prevent`	- Prevention is done either using taints (if Tolerations were given) or anti-affinity.
//	               > Purges any `tolerations` / `gpuTolerations` preemption related configuration
//	               > Purges any `affinity` preemption related configuration
//	               > Adds anti-affinity IF no tolerations were given
func (p *Platform) enrichFunctionPreemptionSpec(ctx context.Context,
	preemptibleNodes *platformconfig.PreemptibleNodes,
	functionConfig *functionconfig.Config) {

	// nothing to do here, configuration is not populated
	if p.Config.Kube.PreemptibleNodes == nil {
		return
	}

	// we do such stuff to allow exposing features before they are exposed on UI
	if preemptionMode, exists := functionConfig.Meta.Annotations["nuclio.io/preemptible-mode"]; exists {
		p.Logger.DebugWithCtx(ctx,
			"Enriching function preemption mode from function annotations",
			"preemptionMode", preemptionMode)
		functionConfig.Spec.PreemptionMode = functionconfig.RunOnPreemptibleNodeMode(preemptionMode)
	}

	// no preemption mode was selected, default to prevent
	if functionConfig.Spec.PreemptionMode == "" {
		functionConfig.Spec.PreemptionMode = p.Config.Kube.PreemptibleNodes.DefaultMode
		p.Logger.DebugWithCtx(ctx,
			"No preemption mode was given, using the default",
			"newPreemptionMode", functionConfig.Spec.PreemptionMode)
	}

	p.Logger.DebugWithCtx(ctx,
		"Enriching function spec for given preemption mode",
		"functionName", functionConfig.Meta.Name,
		"preemptionMode", functionConfig.Spec.PreemptionMode)

	switch functionConfig.Spec.PreemptionMode {
	case functionconfig.RunOnPreemptibleNodesNone:

		// do nothing
		break

	case functionconfig.RunOnPreemptibleNodesPrevent:

		// ensure no preemptible node tolerations
		functionConfig.PruneTolerations(preemptibleNodes.Tolerations)
		functionConfig.PruneTolerations(preemptibleNodes.GPUTolerations)

		// ensure no preemptible node selector
		functionConfig.PruneNodeSelector(preemptibleNodes.NodeSelector)

		// if tolerations were given, purge `affinity` preemption related configuration
		if preemptibleNodes.Tolerations != nil {
			functionConfig.
				PruneAffinityNodeSelectorRequirement(
					preemptibleNodes.CompileAffinityByLabelSelector(v1.NodeSelectorOpIn), "oneOf")

			// prevention is done by tolerations (as spec was explicitly given)
			// and thus, stop here
			break
		}

		// initial affinity
		if functionConfig.Spec.Affinity == nil {
			functionConfig.Spec.Affinity = &v1.Affinity{}
		}

		// initial node affinity
		if functionConfig.Spec.Affinity.NodeAffinity == nil {
			functionConfig.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}

		// using a single term with potentially multiple expressions to ensure affinity.
		// when having multiple terms, pod scheduling is succeeded if at least one
		// term is satisfied.
		functionConfig.
			Spec.
			Affinity.
			NodeAffinity.
			RequiredDuringSchedulingIgnoredDuringExecution = &v1.NodeSelector{
			NodeSelectorTerms: preemptibleNodes.CompileAntiAffinityByLabelSelectorNoScheduleOnMatchingNodes(),
		}

	case functionconfig.RunOnPreemptibleNodesConstrain:

		// remove anti affinity even thought we assign affinity below
		// which will override the same fields.
		// doing it here for future proofing
		functionConfig.
			PruneAffinityNodeSelectorRequirement(
				preemptibleNodes.CompileAffinityByLabelSelector(v1.NodeSelectorOpNotIn), "matchAll")

		// enrich with tolerations
		functionConfig.EnrichWithTolerations(preemptibleNodes.Tolerations)

		// in case function pod requires gpu resource(s), enrich with gpu tolerations
		if functionConfig.Spec.PositiveGPUResourceLimit() {
			functionConfig.EnrichWithTolerations(preemptibleNodes.GPUTolerations)
		}

		// initial affinity
		if functionConfig.Spec.Affinity == nil {
			functionConfig.Spec.Affinity = &v1.Affinity{}
		}

		// initial node affinity
		if functionConfig.Spec.Affinity.NodeAffinity == nil {
			functionConfig.Spec.Affinity.NodeAffinity = &v1.NodeAffinity{}
		}

		// using a single term with potentially multiple expressions to ensure affinity.
		// when having multiple terms, pod scheduling is succeeded if at least one
		// term is satisfied.
		functionConfig.
			Spec.
			Affinity.
			NodeAffinity.
			RequiredDuringSchedulingIgnoredDuringExecution = &v1.NodeSelector{
			NodeSelectorTerms: preemptibleNodes.CompileAffinityByLabelSelectorScheduleOnOneOfMatchingNodes(),
		}

	case functionconfig.RunOnPreemptibleNodesAllow:

		// purges any `affinity` / `anti-affinity` preemption related configuration
		// remove anti-affinity
		functionConfig.
			PruneAffinityNodeSelectorRequirement(
				preemptibleNodes.CompileAffinityByLabelSelector(v1.NodeSelectorOpNotIn), "matchAll")

		// remove affinity
		functionConfig.
			PruneAffinityNodeSelectorRequirement(
				preemptibleNodes.CompileAffinityByLabelSelector(v1.NodeSelectorOpIn), "oneOf")

		// remove preemptible nodes constrain
		functionConfig.PruneNodeSelector(preemptibleNodes.NodeSelector)

		// enrich with tolerations
		functionConfig.EnrichWithTolerations(preemptibleNodes.Tolerations)

		// in case function pod requires gpu resource(s), enrich with gpu tolerations
		if functionConfig.Spec.PositiveGPUResourceLimit() {
			functionConfig.EnrichWithTolerations(preemptibleNodes.GPUTolerations)
		}

	default:

		// nothing to do here
		break
	}
}

func (p *Platform) enrichInitContainersSpec(functionConfig *functionconfig.Config) {
	for _, initContainer := range functionConfig.Spec.InitContainers {
		p.enrichContainerSpec(initContainer, functionConfig)
	}
}

func (p *Platform) enrichSidecarsSpec(functionConfig *functionconfig.Config) {
	for _, sidecar := range functionConfig.Spec.Sidecars {
		p.enrichContainerSpec(sidecar, functionConfig)
	}
}

func (p *Platform) enrichContainerSpec(container *v1.Container, functionConfig *functionconfig.Config) {
	// enrich env vars
	if container.Env == nil {
		container.Env = make([]v1.EnvVar, 0)
	}
	container.Env = common.MergeEnvSlices(container.Env, functionConfig.Spec.Env)

	// enrich envFrom - propagate function-level bulk secret/configmap mounts to the container,
	// skipping entries already present to avoid duplicates.
	// This ensures init containers and sidecars receive the same envFrom sources as the main processor container
	container.EnvFrom = common.MergeEnvFromSlices(container.EnvFrom, functionConfig.Spec.EnvFrom)

	// image pull policy
	if container.ImagePullPolicy == "" {
		container.ImagePullPolicy = functionConfig.Spec.ImagePullPolicy
	}
}

func (p *Platform) clearCallStack(message string) string {
	if message == "" {
		return ""
	}

	splitMessage := strings.Split(message, "\nCall stack:\n")
	return splitMessage[0]
}

func (p *Platform) setScaleToZeroSpec(functionSpec *functionconfig.Spec) error {

	// If function already has scale to zero spec, don't override it
	if functionSpec.ScaleToZero != nil {
		return nil
	}

	if p.Config.ScaleToZero.Mode == platformconfig.EnabledScaleToZeroMode {
		functionSpec.ScaleToZero = &functionconfig.ScaleToZeroSpec{
			ScaleResources: p.Config.ScaleToZero.ScaleResources,
		}
	}

	return nil
}

func (p *Platform) getFunction(ctx context.Context,
	getFunctionOptions *platform.GetFunctionsOptions) (*nuclioio.NuclioFunction, error) {
	p.Logger.DebugWithCtx(ctx, "Getting function",
		"namespace", getFunctionOptions.Namespace,
		"name", getFunctionOptions.Name)

	// get specific function CR
	function, err := p.consumer.NuclioClientSet.GetNuclioFunction(ctx,
		getFunctionOptions.Namespace,
		getFunctionOptions.Name)
	if err != nil {

		// if we didn't find the function, return nothing
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, errors.Wrap(err, "Failed to get a function")
	}

	p.Logger.DebugWithCtx(ctx, "Completed getting function",
		"name", getFunctionOptions.Name,
		"namespace", getFunctionOptions.Namespace,
		"function", function)

	return function, nil
}

func (p *Platform) getFunctionInstanceAndConfig(ctx context.Context,
	getFunctionOptions *platform.GetFunctionsOptions) (*nuclioio.NuclioFunction, *functionconfig.ConfigWithStatus, error) {
	functionInstance, err := p.getFunction(ctx, getFunctionOptions)
	if err != nil {
		return nil, nil, errors.Wrap(err, "Failed to get a function")
	}

	// found function instance, return as function config
	if functionInstance != nil {
		initializedFunctionInstance, err := nuclioclient.NewFunction(p.Logger, p, functionInstance, p.consumer)
		if err != nil {
			return nil, nil, errors.Wrap(err, "Failed to create a new function instance")
		}
		if getFunctionOptions.EnrichWithAPIGateways {
			if err := p.enrichFunctionsWithAPIGateways(ctx,
				[]platform.Function{initializedFunctionInstance},
				getFunctionOptions.Namespace); err != nil {
				return nil, nil, errors.Wrap(err, "Failed to enrich function with api gateway")
			}
			functionInstance.Status.APIGateways = initializedFunctionInstance.GetConfigWithStatus().Status.APIGateways
		}
		return functionInstance, initializedFunctionInstance.GetConfigWithStatus(), nil
	}
	return nil, nil, nil
}

func (p *Platform) platformAPIGatewayToAPIGateway(platformAPIGateway *platform.APIGatewayConfig, apiGateway *nuclioio.NuclioAPIGateway) {
	apiGateway.Name = platformAPIGateway.Meta.Name
	apiGateway.Namespace = platformAPIGateway.Meta.Namespace
	apiGateway.Labels = platformAPIGateway.Meta.Labels
	apiGateway.Annotations = platformAPIGateway.Meta.Annotations
	apiGateway.Spec = platformAPIGateway.Spec
	apiGateway.Status = platformAPIGateway.Status
}

func (p *Platform) platformFunctionEventToFunctionEvent(platformFunctionEvent *platform.FunctionEventConfig, functionEvent *nuclioio.NuclioFunctionEvent) {
	functionEvent.Name = platformFunctionEvent.Meta.Name
	functionEvent.Namespace = platformFunctionEvent.Meta.Namespace
	functionEvent.Labels = platformFunctionEvent.Meta.Labels
	functionEvent.Annotations = platformFunctionEvent.Meta.Annotations
	functionEvent.Spec = platformFunctionEvent.Spec // deep copy instead?
}

func (p *Platform) enrichAPIGatewayConfig(ctx context.Context,
	apiGatewayConfig *platform.APIGatewayConfig,
	existingApiGatewayConfig *nuclioio.NuclioAPIGateway) {

	// meta
	if apiGatewayConfig.Meta.Name == "" {
		apiGatewayConfig.Meta.Name = apiGatewayConfig.Spec.Name
	}

	// spec
	if apiGatewayConfig.Spec.Name == "" {
		apiGatewayConfig.Spec.Name = apiGatewayConfig.Meta.Name
	}

	if apiGatewayConfig.Meta.Labels == nil {
		apiGatewayConfig.Meta.Labels = map[string]string{}
	}

	if apiGatewayConfig.Spec.Host == "" {
		templateData := map[string]interface{}{
			"Name":         apiGatewayConfig.Meta.Name,
			"ResourceName": apiGatewayConfig.Meta.Name,
			"Namespace":    apiGatewayConfig.Meta.Namespace,
			"ProjectName":  apiGatewayConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName],
		}
		if apiGatewayHost, err := p.renderIngressHost(ctx, common.DefaultIngressHostTemplate, templateData, 8); err == nil {
			apiGatewayConfig.Spec.Host = apiGatewayHost
		}
	}

	// enrich project name if not exists or value is empty
	if existingApiGatewayConfig != nil {
		if value, exist := apiGatewayConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName]; value == "" || !exist {
			apiGatewayConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName] =
				existingApiGatewayConfig.Labels[common.NuclioResourceLabelKeyProjectName]
		}
	}

	p.EnrichLabels(ctx, apiGatewayConfig.Meta.Labels)
}

func (p *Platform) validateAPIGatewayMeta(platformAPIGatewayMeta *platform.APIGatewayMeta) error {
	if platformAPIGatewayMeta.Name == "" {
		return nuclio.NewErrBadRequest("Api gateway name must be provided in metadata")
	}

	// validate api gateway name is according to k8s convention
	errorMessages := content.IsLabelKey(platformAPIGatewayMeta.Name)
	if len(errorMessages) != 0 {
		joinedErrorMessage := strings.Join(errorMessages, ", ")
		return nuclio.NewErrBadRequest(fmt.Sprintf(
			"Api gateway name doesn't conform to k8s naming convention. Errors: %s",
			joinedErrorMessage))
	}

	if platformAPIGatewayMeta.Namespace == "" {
		return nuclio.NewErrBadRequest("Api gateway namespace must be provided in metadata")
	}

	return nil
}

func (p *Platform) validateAPIGatewayConfig(ctx context.Context,
	apiGateway *platform.APIGatewayConfig,
	validateFunctionsExistence bool,
	existingAPIGateway *nuclioio.NuclioAPIGateway,
	permissionOptions *opaclient.PermissionOptions) error {

	// general validations
	if apiGateway.Spec.Name != apiGateway.Meta.Name {
		return nuclio.NewErrBadRequest("Api gateway metadata.name must match api gateway spec.name")
	}

	// not a reserved name
	if common.StringInSlice(apiGateway.Spec.Name, p.ResolveReservedResourceNames()) {
		return nuclio.NewErrPreconditionFailed(fmt.Sprintf("Api gateway name '%s' is reserved and cannot be used",
			apiGateway.Spec.Name))
	}

	// meta
	if err := p.validateAPIGatewayMeta(&apiGateway.Meta); err != nil {
		return errors.Wrap(err, "Failed to validate API-gateway metadata")
	}

	// spec
	if err := ValidateAPIGatewaySpec(&apiGateway.Spec); err != nil {
		return errors.Wrap(err, "Failed to validate the API-gateway spec")
	}

	if existingAPIGateway != nil {
		if existingAPIGateway.Labels[common.NuclioResourceLabelKeyProjectName] !=
			apiGateway.Meta.Labels[common.NuclioResourceLabelKeyProjectName] {
			return nuclio.NewErrBadRequest("Changing project name to an existing api gateway is not allowed")
		}
	}

	// applies to both create and update: a project stuck creating/deleting should not accept
	// new api gateway config, whether that's creating or updating a gateway
	if err := p.ValidateProjectExistsAndSynced(ctx, &functionconfig.Config{
		Meta: functionconfig.Meta{
			Namespace: apiGateway.Meta.Namespace,
			Labels:    apiGateway.Meta.Labels,
		},
	}); err != nil {
		return errors.Wrap(err, "Project existence validation failed")
	}

	// get upstream functions for validating functions existence
	upstreamFunctions, err := p.getAPIGatewayUpstreamFunctions(ctx, apiGateway, validateFunctionsExistence)
	if err != nil {
		return errors.Wrap(err, "Failed to get api gateway upstream functions")
	}

	if permissionOptions != nil {
		if err := p.authorizeAPIGatewayUpstreamFunctions(ctx, upstreamFunctions, permissionOptions); err != nil {
			return errors.Wrap(err, "Failed to authorize api gateway upstream functions")
		}
	}

	// ingresses
	if err := p.validateAPIGatewayIngresses(ctx, apiGateway); err != nil {
		return errors.Wrap(err, "Failed to validate ingresses")
	}

	if err := p.validateAPIGatewayAuthentication(apiGateway); err != nil {
		return errors.Wrap(err, "Failed to validate authentication")
	}

	return nil
}

func (p *Platform) enrichAndValidateFunctionConfig(ctx context.Context, functionConfig *functionconfig.Config, autofix bool) error {
	if err := p.EnrichFunctionConfig(ctx, functionConfig); err != nil {
		return errors.Wrap(err, "Failed to enrich a function configuration")
	}
	return p.ValidateFunctionConfigWithRetry(ctx, functionConfig, autofix)
}

func (p *Platform) validateServiceType(functionConfig *functionconfig.Config) error {
	serviceType := functionconfig.ResolveFunctionServiceType(&functionConfig.Spec, p.Config.Kube.DefaultServiceType)
	switch serviceType {
	case "":

		// empty means - let it be enriched by default
		return nil
	case v1.ServiceTypeNodePort, v1.ServiceTypeClusterIP:
		return nil
	default:
		return nuclio.NewErrBadRequest(fmt.Sprintf("Unsupported service type %s", serviceType))
	}
}

// validateExternalAuthenticationIssuer verifies that the project's issuer ConfigMap exists and holds the
// function's issuer. The ConfigMap is written elsewhere, so a function can only select an issuer that is already in it.
func (p *Platform) validateExternalAuthenticationIssuer(ctx context.Context, functionConfig *functionconfig.Config) error {
	if !p.Config.IsFunctionAuthenticationEnabled() {
		return nil
	}

	httpTrigger, err := functionconfig.GetHTTPTrigger(functionConfig.Spec.Triggers)
	if err != nil {
		// a function without exactly one http trigger has no authentication mode to validate
		return nil
	}

	authConfig, err := auth.FunctionAuthConfigFromAttributes(httpTrigger.Attributes, p.Config.Authentication.DefaultMode)
	if err != nil {
		return errors.Wrap(nuclio.WrapErrBadRequest(err), "Failed to resolve function authentication")
	}
	if authConfig.Mode != auth.AuthenticationModeExternal {
		// issuer validation is only relevant for external authentication mode
		return nil
	}

	projectName, ok := functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName]
	if !ok {
		return nuclio.NewErrBadRequest("Function does not have a project label, cannot validate authentication issuer")
	}
	if projectName == "" {
		return nuclio.NewErrBadRequest("Function has an empty project label, cannot validate authentication issuer")
	}

	configMapName := auth.IssuerConfigMapName(p.Config.Authentication.GetIssuerConfigMapPrefix(), projectName)
	configMap, err := p.consumer.KubeClientSet.GetConfigMap(ctx, functionConfig.Meta.Namespace, configMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nuclio.NewErrBadRequest(fmt.Sprintf("Issuer ConfigMap of the project is missing. Project: %s, ConfigMap: %s",
				projectName,
				configMapName))
		}
		return errors.Wrapf(err, "Failed to get issuer ConfigMap: %s", configMapName)
	}

	if _, found := configMap.Data[authConfig.ExternalIssuer]; !found {
		return nuclio.NewErrBadRequest(fmt.Sprintf("Issuer is not defined in the project. Project: %s, Issuer: %s",
			projectName,
			authConfig.ExternalIssuer))
	}
	return nil
}

func (p *Platform) validateServiceAccount(ctx context.Context, functionConfig *functionconfig.Config) error {
	// if function does not have service account specified, skip validation
	if functionConfig.Spec.ServiceAccount == "" {
		return nil
	}

	projectName, ok := functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName]
	if !ok {
		return errors.New("Function does not have a project label, cannot validate service account")
	}

	if !p.Config.Kube.IsConfiguredToVerifyServiceAccount() {
		return nil
	}

	if _, err := utils.EnrichAndValidateServiceAccount(ctx,
		p.consumer.KubeClientSet,
		p.Config.Kube.DefaultFunctionServiceAccount,
		p.Config.Kube.ProjectSecretTemplate,
		p.Config.Kube.ProjectSecretDefaultServiceAccountKey,
		p.Config.Kube.ProjectSecretAllowedServiceAccountsKey,
		p.Config.Kube.ProjectSecretForbiddenServiceAccountsKey,
		p.Config.Kube.DefaultForbiddenServiceAccounts,
		functionConfig.Spec.ServiceAccount,
		projectName,
		functionConfig.Meta.Namespace,
		false); err != nil {
		return errors.Wrap(err, "Failed to validate service account")
	}
	return nil
}

// cronTriggersAuthenticateWithServiceAccount reports whether the CronJob should authenticate with a service account token,
// based on the function's authentication mode and the HTTP trigger mode.
func (p *Platform) cronTriggersAuthenticateWithServiceAccount(functionConfig *functionconfig.Config) bool {
	if !p.Config.IsFunctionAuthenticationEnabled() {
		return false
	}

	// a function without a valid http trigger mode has nothing to authenticate against
	authMode, err := functionconfig.GetHTTPTriggerMode(functionConfig.Spec.Triggers)
	if err != nil {
		return false
	}

	return auth.AuthenticationMode(authMode) == auth.AuthenticationModeAPI ||
		auth.AuthenticationMode(authMode) == auth.AuthenticationModeBrowser
}

// validateCronTriggersServiceAccount validates the cron triggers' service accounts like a function's own service account.
// An unset one falls back to the platform default, so it is an error only when no default is configured.
func (p *Platform) validateCronTriggersServiceAccount(ctx context.Context, functionConfig *functionconfig.Config) error {
	if !p.cronTriggersAuthenticateWithServiceAccount(functionConfig) {
		return nil
	}

	for triggerName, trigger := range functionconfig.GetTriggersByKind(functionConfig.Spec.Triggers, "cron") {
		var cronConfiguration cron.Configuration
		if err := mapstructure.Decode(trigger.Attributes, &cronConfiguration); err != nil {
			return errors.Wrapf(nuclio.WrapErrBadRequest(err), "Failed to decode cron trigger attributes. Trigger: %s", triggerName)
		}
		serviceAccount := strings.TrimSpace(cronConfiguration.ServiceAccount)
		if serviceAccount == "" {
			if p.Config.Kube.DefaultCronTriggerServiceAccount == "" {
				return nuclio.NewErrBadRequest(fmt.Sprintf(
					"Cron trigger service account is not set; set the trigger's serviceAccount attribute "+
						"or the platform config: kube.defaultCronTriggerServiceAccount. Trigger: %s",
					triggerName))
			}
			continue
		}

		// fail the deployment fast, rather than the CronJob creation on reconcile
		if errs := validation.IsDNS1123Subdomain(serviceAccount); len(errs) > 0 {
			return nuclio.NewErrBadRequest(fmt.Sprintf(
				"Cron trigger service account is invalid: %s. Trigger: %s, service account: %s",
				strings.Join(errs, "; "),
				triggerName,
				serviceAccount))
		}

		if !p.Config.Kube.IsConfiguredToVerifyServiceAccount() {
			continue
		}

		projectName, ok := functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName]
		if !ok {
			return errors.New("Function does not have a project label, cannot validate cron trigger service account")
		}

		if _, err := utils.EnrichAndValidateServiceAccount(ctx,
			p.consumer.KubeClientSet,
			p.Config.Kube.DefaultCronTriggerServiceAccount,
			p.Config.Kube.ProjectSecretTemplate,
			p.Config.Kube.ProjectSecretDefaultServiceAccountKey,
			p.Config.Kube.ProjectSecretAllowedServiceAccountsKey,
			p.Config.Kube.ProjectSecretForbiddenServiceAccountsKey,
			p.Config.Kube.DefaultForbiddenServiceAccounts,
			serviceAccount,
			projectName,
			functionConfig.Meta.Namespace,
			false); err != nil {
			return errors.Wrapf(nuclio.WrapErrBadRequest(err), "Failed to validate cron trigger service account. Trigger: %s", triggerName)
		}
	}

	return nil
}

// validateSecretsAllowed ensures that the function does not reference any project secrets
// that belong to a different project. It checks all secret references defined in EnvFrom,
// Env, and Volumes
func (p *Platform) validateSecretsAllowed(ctx context.Context, functionConfig *functionconfig.Config) error {
	if p.GetConfig().Kube.ProjectSecretTemplate == "" {
		return nil
	}

	projectName, ok := functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName]
	if !ok {
		return errors.New("Function does not have a project label, cannot validate secrets")
	}

	projectSecretName, err := utils.RenderProjectSecretName(p.GetConfig().Kube.ProjectSecretTemplate, projectName)
	if err != nil {
		return errors.Wrap(err, "Failed to render project secret name")
	}

	projectSecretPrefix, err := utils.RenderProjectSecretName(p.GetConfig().Kube.ProjectSecretTemplate, "")
	if err != nil {
		return errors.Wrap(err, "Failed to render project secret prefix")
	}

	for _, secret := range functionConfig.Spec.EnvFrom {
		if secret.SecretRef != nil {
			secretName := secret.SecretRef.Name
			if err = p.validateSecretIsAllowed(secretName, projectSecretPrefix, projectSecretName); err != nil {
				return errors.Wrap(err, "Failed to validate Spec.EnvFrom")
			}
		}
	}

	for _, secret := range functionConfig.Spec.Env {
		if secret.ValueFrom != nil && secret.ValueFrom.SecretKeyRef != nil {
			secretName := secret.ValueFrom.SecretKeyRef.Name
			if err = p.validateSecretIsAllowed(secretName, projectSecretPrefix, projectSecretName); err != nil {
				return errors.Wrap(err, "Failed to validate spec.Env")
			}
		}
	}

	for _, volume := range functionConfig.Spec.Volumes {
		if volume.Volume.Secret != nil {
			secretName := volume.Volume.Secret.SecretName
			if err = p.validateSecretIsAllowed(secretName, projectSecretPrefix, projectSecretName); err != nil {
				return errors.Wrap(err, "Failed to validate spec.Volumes")
			}
		}
	}
	return nil
}

func (p *Platform) validateSecretIsAllowed(secretName, projectSecretPrefix, projectSecretName string) error {
	if strings.HasPrefix(secretName, projectSecretPrefix) && secretName != projectSecretName {
		return errors.New(fmt.Sprintf("Secret %s is not allowed. It belongs to a different project", secretName))
	}
	return nil
}

func (p *Platform) validateCronTriggers(functionConfig *functionconfig.Config) error {
	if len(functionconfig.GetTriggersByKind(functionConfig.Spec.Triggers, "cron")) == 0 {
		return nil
	}

	if functionConfig.Spec.DisableDefaultHTTPTrigger != nil && *functionConfig.Spec.DisableDefaultHTTPTrigger &&
		len(functionconfig.GetTriggersByKind(functionConfig.Spec.Triggers, "http")) == 0 &&
		p.Config.CronTriggerCreationMode == platformconfig.KubeCronTriggerCreationMode {
		return errors.New("Cron trigger in `kube` mode cannot be created when default http trigger " +
			"creation is disabled and there is no other http trigger. " +
			"Either enable default http trigger creation or create custom http trigger")
	}

	if !p.Config.IsFunctionAuthenticationEnabled() {
		return nil
	}

	authMode, err := functionconfig.GetHTTPTriggerMode(functionConfig.Spec.Triggers)
	if err != nil {
		// a function without exactly one http trigger has no authentication mode to validate
		return nil
	}

	// in kube mode cron calls authenticate with a service account token, which an external function does not accept
	// (processor mode runs internally and needs no authentication)
	if auth.AuthenticationMode(authMode) == auth.AuthenticationModeExternal &&
		p.Config.CronTriggerCreationMode == platformconfig.KubeCronTriggerCreationMode {
		return nuclio.NewErrBadRequest("Cron triggers are not supported on a function with external authentication")
	}
	return nil
}

func (p *Platform) enrichHTTPTriggers(ctx context.Context, functionConfig *functionconfig.Config) error {

	serviceType := functionconfig.ResolveFunctionServiceType(&functionConfig.Spec, p.Config.Kube.DefaultServiceType)

	for triggerName, trigger := range functionconfig.GetTriggersByKind(functionConfig.Spec.Triggers, "http") {
		p.enrichTriggerWithServiceType(ctx, functionConfig, &trigger, serviceType)
		if err := p.enrichHTTPTriggerIngresses(ctx, &trigger, functionConfig); err != nil {
			return errors.Wrap(err, "Failed to enrich HTTP trigger ingresses")
		}
		functionConfig.Spec.Triggers[triggerName] = trigger
	}

	return nil
}

func (p *Platform) validateFunctionHasNoAPIGateways(ctx context.Context, deleteFunctionOptions *platform.DeleteFunctionOptions) error {
	var functionToAPIGateways map[string][]string
	var err error

	// generate function to api gateways mapping
	if functionToAPIGateways, err = p.generateFunctionToAPIGatewaysMapping(ctx, deleteFunctionOptions.FunctionConfig.Meta.Namespace); err != nil {
		return errors.Wrap(err, "Failed to get a function to API-gateways mapping")
	}

	if len(functionToAPIGateways[deleteFunctionOptions.FunctionConfig.Meta.Name]) > 0 {
		return platform.ErrFunctionIsUsedByAPIGateways
	}

	return nil
}

func (p *Platform) enrichTriggerWithServiceType(ctx context.Context,
	functionConfig *functionconfig.Config,
	trigger *functionconfig.Trigger,
	serviceType v1.ServiceType) {

	if trigger.Attributes == nil {
		trigger.Attributes = map[string]interface{}{}
	}

	if triggerServiceType, serviceTypeExists := trigger.Attributes["serviceType"]; !serviceTypeExists ||
		triggerServiceType == "" ||
		triggerServiceType == nil {

		p.Logger.DebugWithCtx(ctx, "Enriching function HTTP trigger with service type",
			"functionName", functionConfig.Meta.Name,
			"triggerName", trigger.Name,
			"serviceType", serviceType)
		trigger.Attributes["serviceType"] = serviceType
	}
}

func (p *Platform) validateAPIGatewayIngresses(ctx context.Context, apiGatewayConfig *platform.APIGatewayConfig) error {

	// create a map to be used for ingress host and path-availability validation
	apiGatewayIngresses := map[string]functionconfig.Ingress{
		"agw-ingress": {
			Host:  apiGatewayConfig.Spec.Host,
			Paths: []string{apiGatewayConfig.Spec.Path},
		},
	}

	ingressName := IngressNameFromAPIGatewayName(apiGatewayConfig.Meta.Name, false)
	ingressNameWithCanary := IngressNameFromAPIGatewayName(apiGatewayConfig.Meta.Name, true)
	listIngressesOptions := metav1.ListOptions{

		// validate ingresses not created by this api gateway (whether it has canary deployment or not)
		FieldSelector: fmt.Sprintf("metadata.name!=%s,metadata.name!=%s", ingressName, ingressNameWithCanary),
	}

	if err := p.validateIngressHostAndPathAvailability(ctx,
		listIngressesOptions,
		apiGatewayConfig.Meta.Namespace,
		apiGatewayIngresses); err != nil {
		return errors.Wrap(err, "Failed to validate the API-gateway host and path availability")
	}

	return nil
}

func (p *Platform) validateSidecarSpec(functionConfig *functionconfig.Config) error {
	portNames := make(map[string]bool)
	portNumbers := make(map[int32]bool)

	for _, sidecar := range functionConfig.Spec.Sidecars {
		if err := p.validateContainerSpec(sidecar); err != nil {
			return nuclio.WrapErrBadRequest(err)
		}

		if err := p.validateContainerPorts(functionConfig, sidecar, portNames, portNumbers); err != nil {
			return nuclio.WrapErrBadRequest(err)
		}

		if err := p.validateSidecarNameNotReserved(functionConfig, sidecar); err != nil {
			return nuclio.WrapErrBadRequest(err)
		}
	}

	if err := p.validateSidecarPortNames(functionConfig, portNames); err != nil {
		return nuclio.WrapErrBadRequest(err)
	}

	return nil
}

// functionAuthenticationEnabled reports whether the auth-proxy sidecar will be injected in front of the
// function - gated by the platform-wide feature flag AND the function's HTTP trigger declaring a
// function-level authenticationMode.
func (p *Platform) functionAuthenticationEnabled(functionConfig *functionconfig.Config) (bool, error) {
	if !p.IsFunctionAuthenticationEnabled() {
		return false, nil
	}

	authenticationEnabled, err := functionconfig.AuthenticationEnabledForTriggers(functionConfig.Spec.Triggers)
	if err != nil {
		return false, nuclio.WrapErrBadRequest(err)
	}

	return authenticationEnabled, nil
}

// validateSidecarNameNotReserved rejects a user-supplied sidecar named abstract.AuthProxySidecarContainerName,
// which is reserved for the platform-injected auth-proxy sidecar (see functionres.injectAuthProxySidecar).
func (p *Platform) validateSidecarNameNotReserved(functionConfig *functionconfig.Config, sidecar *v1.Container) error {
	if authProxyEnabled, err := p.functionAuthenticationEnabled(functionConfig); err != nil {
		return err
	} else if !authProxyEnabled {
		return nil
	}

	if sidecar.Name == abstract.AuthProxySidecarContainerName {
		return nuclio.NewErrBadRequest(fmt.Sprintf("Reserved sidecar name: %s",
			abstract.AuthProxySidecarContainerName))
	}
	return nil
}

// validateSidecarPortNames rejects a user-defined sidecar port name that the auth-proxy sidecar will itself
// bind to front a sidecar port. Container-port names are unique within a pod
func (p *Platform) validateSidecarPortNames(functionConfig *functionconfig.Config,
	portNames map[string]bool) error {
	if authProxyEnabled, err := p.functionAuthenticationEnabled(functionConfig); err != nil {
		return err
	} else if !authProxyEnabled {
		return nil
	}

	for _, authProxyPortName := range authProxySidecarPortNames(functionConfig) {
		if portNames[authProxyPortName] {
			return nuclio.NewErrBadRequest(fmt.Sprintf(
				"Port name is taken by the auth-proxy sidecar: %s", authProxyPortName))
		}
	}
	return nil
}

// authProxySidecarPortNames returns the container-port names the auth-proxy sidecar will bind to front the
// function's sidecar ports. The mapping is positional, so the names follow from the number of sidecar ports.
func authProxySidecarPortNames(functionConfig *functionconfig.Config) []string {
	sidecarPortCount := 0
	for _, sidecar := range functionConfig.Spec.Sidecars {
		sidecarPortCount += len(sidecar.Ports)
	}

	portNames := make([]string, 0, sidecarPortCount)
	for portIndex := 0; portIndex < sidecarPortCount; portIndex++ {
		listenPort := abstract.AuthProxySidecarListenPortRangeStart + portIndex
		if listenPort > abstract.AuthProxySidecarListenPortRangeEnd {
			break
		}
		portNames = append(portNames, abstract.AuthProxySidecarPortName(listenPort))
	}
	return portNames
}

func (p *Platform) validateInitContainersSpec(functionConfig *functionconfig.Config) error {
	for _, initContainer := range functionConfig.Spec.InitContainers {
		if err := p.validateContainerSpec(initContainer); err != nil {
			return nuclio.WrapErrBadRequest(err)
		}
	}

	return nil
}

func (p *Platform) validateContainerSpec(container *v1.Container) error {
	if container.Name == "" {
		return nuclio.NewErrBadRequest("Container name must be provided")
	}

	if container.Image == "" {
		return nuclio.NewErrBadRequest(fmt.Sprintf("Container image must be provided for container %s", container.Name))
	}

	return nil
}

func (p *Platform) validateContainerPorts(functionConfig *functionconfig.Config,
	container *v1.Container,
	portNames map[string]bool,
	portNumbers map[int32]bool) error {
	if container.Ports != nil {
		authProxyEnabled, err := p.functionAuthenticationEnabled(functionConfig)
		if err != nil {
			return err
		}

		for _, port := range container.Ports {
			// validate container port exists
			if port.ContainerPort == 0 {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Container port must be provided for container %s", container.Name))
			}

			// validate container port is not reserved
			if lo.Contains[int]([]int{
				abstract.FunctionContainerHTTPPort,
				abstract.FunctionContainerWebAdminHTTPPort,
				abstract.FunctionContainerHealthCheckHTTPPort,
				abstract.FunctionContainerMetricPort,
			}, int(port.ContainerPort)) {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Container port %d is reserved for Nuclio internal use", port.ContainerPort))
			}

			// when function-level auth is active, the port the auth-proxy fronts the processor on and the
			// band it listens on to front sidecar ports are also reserved
			if authProxyEnabled &&
				(port.ContainerPort == abstract.AuthProxyProcessorListenPort ||
					(port.ContainerPort >= abstract.AuthProxySidecarListenPortRangeStart &&
						port.ContainerPort <= abstract.AuthProxySidecarListenPortRangeEnd)) {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Container port is reserved for Nuclio internal use: %d", port.ContainerPort))
			}

			// validate port name exists
			if port.Name == "" {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Port name must be provided for container %s", container.Name))
			}

			// validate port name is not reserved
			if lo.Contains[string]([]string{
				abstract.FunctionContainerHTTPPortName,
				abstract.FunctionContainerMetricPortName,
			}, port.Name) {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Port name %s is reserved for Nuclio internal use", port.Name))
			}

			// validate port name is unique across all sidecar containers
			if _, exists := portNames[port.Name]; exists {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Port name %s is duplicated across sidecar containers", port.Name))
			}

			// validate port number is unique across all sidecar containers
			if _, exists := portNumbers[port.ContainerPort]; exists {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Port number %d is duplicated across sidecar containers", port.ContainerPort))
			}

			portNames[port.Name] = true
			portNumbers[port.ContainerPort] = true
		}
	}

	return nil
}

func (p *Platform) validateFunctionIngresses(ctx context.Context, functionConfig *functionconfig.Config) error {

	listIngressesOptions := metav1.ListOptions{

		// validate ingresses not created by this function
		FieldSelector: fmt.Sprintf("metadata.name!=%s", IngressNameFromFunctionName(functionConfig.Meta.Name)),
	}

	ingresses := functionconfig.GetFunctionIngresses(functionConfig)
	if err := p.validateIngressHostAndPathAvailability(ctx,
		listIngressesOptions,
		functionConfig.Meta.Namespace,
		ingresses); err != nil {
		return errors.Wrapf(err, "Failed to validate the function-ingress host and path availability")
	}

	return nil
}

func (p *Platform) validateIngressHostAndPathAvailability(ctx context.Context,
	listIngressesOptions metav1.ListOptions,
	namespace string,
	ingresses map[string]functionconfig.Ingress) error {

	// get all ingresses on the namespace
	existingIngresses, err := p.consumer.KubeClientSet.ListIngresses(ctx, namespace, listIngressesOptions)
	if err != nil {
		return errors.Wrap(err, "Failed to list ingresses")
	}

	if len(existingIngresses.Items) == 0 {
		return nil
	}

	// iterate over all ingress instances to validate
	for _, ingressInstance := range ingresses {
		var ingressNormalizedPaths []string

		// normalize ingress instance paths
		for _, path := range ingressInstance.Paths {
			ingressNormalizedPaths = append(ingressNormalizedPaths, common.NormalizeURLPath(path))
		}

		// iterate over all existing ingresses to see if any of them matches host+path of the args ingresses
		for _, existingIngressInstance := range existingIngresses.Items {
			for _, existingIngressRule := range existingIngressInstance.Spec.Rules {
				if ingressInstance.Host == existingIngressRule.Host {

					// if rule HTTP struct is nil - return conflict error only if some path is empty
					if existingIngressRule.HTTP == nil {
						if common.StringInSlice("/", ingressNormalizedPaths) {
							return platform.ErrIngressHostPathInUse
						}

						// rule host HTTP struct is nil - continue to the next rule
						continue
					}

					// check if one of the paths matches on of our paths
					for _, existingIngressPath := range existingIngressRule.HTTP.Paths {
						normalizedPathInstance := common.NormalizeURLPath(existingIngressPath.Path)
						if common.StringInSlice(normalizedPathInstance, ingressNormalizedPaths) {
							return platform.ErrIngressHostPathInUse
						}
					}
				}
			}
		}
	}

	return nil
}

func (p *Platform) enrichHTTPTriggerIngresses(ctx context.Context,
	httpTrigger *functionconfig.Trigger,
	functionConfig *functionconfig.Config) error {

	ingresses, hasIngresses := httpTrigger.Attributes["ingresses"]
	if !hasIngresses {
		return nil
	}

	templateData := map[string]interface{}{
		"Name":         functionConfig.Meta.Name,
		"ResourceName": functionConfig.Meta.Name,
		"Namespace":    functionConfig.Meta.Namespace,
		"ProjectName":  functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName],
	}

	// iterate over the encoded ingresses map and created ingress structures
	encodedIngresses := ingresses.(map[string]interface{})
	for _, encodedIngress := range encodedIngresses {
		encodedIngressMap := encodedIngress.(map[string]interface{})

		if ingressHostTemplate, hostTemplateFound := encodedIngressMap["hostTemplate"].(string); hostTemplateFound {

			// try infer from attributes, if not use default 8
			hostTemplateRandomCharsLength := 8
			if hostTemplateRandomCharsLengthValue, ok := encodedIngressMap["hostTemplateRandomCharsLength"].(int); ok {
				hostTemplateRandomCharsLength = hostTemplateRandomCharsLengthValue
			}
			renderedIngressHost, err := p.renderIngressHost(ctx, ingressHostTemplate, templateData, hostTemplateRandomCharsLength)
			if err != nil {
				return errors.Wrap(err, "Failed to render ingress host template")
			}
			if ingressHost, ingressHostFound := encodedIngressMap["host"].(string); !ingressHostFound || ingressHost == "" {
				p.Logger.DebugWithCtx(ctx, "Enriching function ingress host from template",
					"renderedIngressHost", renderedIngressHost,
					"functionName", functionConfig.Meta.Name)
				encodedIngressMap["host"] = renderedIngressHost
			}
		}

		if _, ingressPathTypeFound := encodedIngressMap["pathType"].(networkingv1.PathType); !ingressPathTypeFound {
			encodedIngressMap["pathType"] = networkingv1.PathTypeImplementationSpecific
		}
	}
	return nil
}

func (p *Platform) renderIngressHost(ctx context.Context, ingressHostTemplate string, templateData map[string]interface{}, hostTemplateRandomCharsLength int) (string, error) {
	// one way to say "just render me the default"
	if ingressHostTemplate == common.DefaultIngressHostTemplate {
		ingressHostTemplate = p.Config.Kube.DefaultHTTPIngressHostTemplate
	} else {
		p.Logger.DebugWithCtx(ctx,
			"Received custom ingress host template to enrich host with",
			"ingressHostTemplate", ingressHostTemplate)
	}

	// render host with pre-defined data
	renderedIngressHost, err := common.RenderTemplate(ingressHostTemplate, templateData)
	if err != nil {
		return "", err
	}

	return p.alignIngressHostSubdomainLevel(renderedIngressHost, hostTemplateRandomCharsLength), nil
}

// will take a host, split to "."
// for each component, will ensure its max length is not >63
// if it does, it will truncate by randomCharsLength+1 and add "-<random-chars>" to it
func (p *Platform) alignIngressHostSubdomainLevel(host string, randomCharsLength int) string {

	// backdoor to make it stop
	if randomCharsLength == -1 {
		return host
	}
	var reconstructedHost []string
	hostLevels := strings.Split(host, ".")
	for _, hostLevel := range hostLevels {

		// DNS domain level limitation is 63 chars
		if len(hostLevel) <= common.KubernetesDomainLevelMaxLength {
			reconstructedHost = append(reconstructedHost, hostLevel)
			continue
		}
		randomSuffix := common.GenerateRandomString(randomCharsLength, common.SmallLettersAndNumbers)
		truncatedHostLevel := hostLevel[:common.KubernetesDomainLevelMaxLength-randomCharsLength-1]
		truncatedHostLevel = strings.TrimSuffix(truncatedHostLevel, "-")
		reconstructedHost = append(reconstructedHost, fmt.Sprintf("%s-%s", truncatedHostLevel, randomSuffix))
	}
	return strings.Join(reconstructedHost, ".")
}

func (p *Platform) getAPIGatewayUpstreamFunctions(ctx context.Context,
	apiGateway *platform.APIGatewayConfig,
	validateFunctionExistence bool) ([]platform.Function, error) {

	var upstreamFunctionLock sync.Mutex
	var upstreamFunctions []platform.Function

	// get upstream functions
	errGroup, _ := errgroup.WithContext(ctx, p.Logger)
	for _, upstream := range apiGateway.Spec.Upstreams {
		upstream := upstream
		errGroup.Go("GetUpstreamFunction", func() error {
			function, err := p.getFunction(ctx,
				&platform.GetFunctionsOptions{
					Namespace: apiGateway.Meta.Namespace,
					Name:      upstream.NuclioFunction.Name,
				})
			if err != nil {
				return errors.New("Failed to get upstream function")
			}
			if function == nil {
				if validateFunctionExistence {
					return nuclio.NewErrPreconditionFailed(fmt.Sprintf("Function %s does not exist",
						upstream.NuclioFunction.Name))
				}
				return nil
			}

			if function.Labels[common.NuclioResourceLabelKeyProjectName] !=
				apiGateway.Meta.Labels[common.NuclioResourceLabelKeyProjectName] {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Upstream function not found in project: %s",
					upstream.NuclioFunction.Name))
			}

			functionInstance, err := nuclioclient.NewFunction(p.Logger, p, function, p.consumer)
			if err != nil {
				return errors.Wrap(err, "Failed to initialize function")
			}

			upstreamFunctionLock.Lock()
			upstreamFunctions = append(upstreamFunctions, functionInstance)
			upstreamFunctionLock.Unlock()
			return nil
		})
	}

	if err := errGroup.Wait(); err != nil {
		return nil, errors.Wrap(err, "Failed to get upstream functions")
	}
	return upstreamFunctions, nil
}

// authorizeAPIGatewayUpstreamFunctions verifies the caller may read each function the api gateway routes to
func (p *Platform) authorizeAPIGatewayUpstreamFunctions(ctx context.Context,
	upstreamFunctions []platform.Function,
	permissionOptions *opaclient.PermissionOptions) error {

	for _, upstreamFunction := range upstreamFunctions {
		functionConfig := upstreamFunction.GetConfig()
		if _, err := p.QueryOPAFunctionPermissions(ctx,
			functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName],
			functionConfig.Meta.Name,
			opaclient.ActionRead,
			permissionOptions); err != nil {
			return errors.Wrapf(err, "Failed to authorize upstream function %s", functionConfig.Meta.Name)
		}
	}

	return nil
}

func (p *Platform) getProjectCacheKey(projectMeta platform.ProjectMeta, owner string) string {
	return fmt.Sprintf("%s/%s", projectMeta.Name, owner)
}

// validateProbeSpec validates the probe spec with the given probe type
func (p *Platform) validateProbeSpec(probe *v1.Probe) error {
	if probe == nil {
		return nuclio.NewErrBadRequest("Probe configuration must be provided")
	}

	formatProbesErr := func(probeField string) string {
		return fmt.Sprintf("%s must be greater than 0", probeField)
	}

	//InitialDelaySeconds can technically be 0,
	//Reference - https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/#configure-probes
	//But only allow setting it to greater than 0 so that there will always be a delay before the first probe check
	if probe.InitialDelaySeconds < 1 {
		return nuclio.NewErrBadRequest(formatProbesErr("InitialDelaySeconds"))
	}

	if probe.TimeoutSeconds < 1 {
		return nuclio.NewErrBadRequest(formatProbesErr("TimeoutSeconds"))
	}

	if probe.PeriodSeconds < 1 {
		return nuclio.NewErrBadRequest(formatProbesErr("PeriodSeconds"))
	}

	if probe.FailureThreshold < 1 {
		return nuclio.NewErrBadRequest(formatProbesErr("FailureThreshold"))
	}

	return nil
}

func (p *Platform) validateAPIGatewayAuthentication(apiGatewayConfig *platform.APIGatewayConfig) error {
	if p.IsFunctionAuthenticationEnabled() {
		spec := apiGatewayConfig.Spec
		if spec.AuthenticationMode != "" || spec.Authentication != nil {
			return nuclio.NewErrBadRequest(
				"API Gateway authentication is no longer supported; " +
					"configure authentication on the function HTTP trigger " +
					"(spec.triggers.<http>.attributes.authenticationMode) instead")
		}
		return nil
	}

	switch apiGatewayConfig.Spec.AuthenticationMode {
	case auth.AuthenticationModeIguazio:
		// In iguazio authentication mode, overriding the authentication's annotations is restricted by design
		// As the parameters optimized for the Iguazio tokens
		restrictedAnnotations := annotations.GetIguazioAuthenticationModeAnnotations()
		for annotationKey := range apiGatewayConfig.Meta.Annotations {
			if _, isRestrictedAnnotation := restrictedAnnotations[annotationKey]; isRestrictedAnnotation {
				return nuclio.NewErrBadRequest(fmt.Sprintf("Annotation cannot be overridden in iguazio authentication mode - %s", annotationKey))
			}
		}
	default:
	}
	return nil
}

func (p *Platform) checkProjectAuthorization(ctx context.Context,
	projectName string,
	action opaclient.Action,
	permissionOptions *opaclient.PermissionOptions) error {

	// in Iguazio 3.x, the project leader is the source of truth for authorization
	if !p.IsAuthKindIguazioV4() {
		return nil
	}

	_, err := p.QueryOPAProjectPermissions(ctx, projectName, action, permissionOptions)
	return err
}

// newDashboardDeploymentReadyChecker returns a function reporting whether the dashboard deployment has at least one ready replica, that means ready to serve requests.
func newDashboardDeploymentReadyChecker(kubeClientSet kubeclient.Client, namespace string) func(context.Context) (bool, error) {
	deploymentName := common.GetEnvOrDefaultString("NUCLIO_DASHBOARD_DEPLOYMENT_NAME", "nuclio-dashboard")
	return func(ctx context.Context) (bool, error) {
		deployment, err := kubeClientSet.GetDeployment(ctx, namespace, deploymentName)
		if err != nil {
			return false, errors.Wrap(err, "Failed to get dashboard deployment")
		}
		return deployment.Status.ReadyReplicas > 0, nil
	}
}
