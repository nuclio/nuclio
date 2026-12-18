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

package functionres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/authproxy"
	"github.com/nuclio/nuclio/pkg/auth/iguazio/v4/serviceaccounttoken"
	authutils "github.com/nuclio/nuclio/pkg/auth/utils"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/annotations"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/errgroup"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform/abstract"
	"github.com/nuclio/nuclio/pkg/platform/kube"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	"github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio"
	nuclioioclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned"
	"github.com/nuclio/nuclio/pkg/platform/kube/utils"
	"github.com/nuclio/nuclio/pkg/platformconfig"
	"github.com/nuclio/nuclio/pkg/processor"
	processorconfig "github.com/nuclio/nuclio/pkg/processor/config"
	"github.com/nuclio/nuclio/pkg/processor/trigger/cron"
	"github.com/nuclio/nuclio/pkg/processor/trigger/http"

	"dario.cat/mergo"
	"github.com/mitchellh/mapstructure"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	appsv1 "k8s.io/api/apps/v1"
	autosv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

type deploymentResourceMethod string

const (
	createDeploymentResourceMethod deploymentResourceMethod = "create"
	updateDeploymentResourceMethod deploymentResourceMethod = "update"

	// env vars carrying a function's basicAuth credentials into its cron job pod; each name is also referenced by curl
	cronTriggerBasicAuthUsernameEnvVar = "NUCLIO_CRON_TRIGGER_BASIC_AUTH_USERNAME"
	cronTriggerBasicAuthPasswordEnvVar = "NUCLIO_CRON_TRIGGER_BASIC_AUTH_PASSWORD"

	// issuerVolumeName is the pod volume holding the function's trusted issuer, mounted on the auth-proxy sidecar only
	issuerVolumeName = "issuer-config-volume"
)

//
// Client
//

type lazyClient struct {
	logger                        logger.Logger
	kubeClientSet                 kubeclient.Client
	nuclioClientSet               nuclioioclient.Interface
	classLabels                   labels.Set
	platformConfigurationProvider PlatformConfigurationProvider
	nodeScaleUpSleepTimeout       time.Duration
}

func NewLazyClient(parentLogger logger.Logger,
	kubeClientSet kubeclient.Client,
	nuclioClientSet nuclioioclient.Interface) (Client, error) {

	newClient := lazyClient{
		logger:          parentLogger.GetChild("functionres"),
		kubeClientSet:   kubeClientSet,
		nuclioClientSet: nuclioClientSet,
		classLabels:     make(labels.Set),

		// TODO: make this value configurable
		// from k8s docs (https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/FAQ.md#how-does-scale-up-work):
		// autoscale cycle is at least 10s.
		// We saw that this value was not enough in GKE and AKS, so to mitigate the wait was increased to 60 sec
		nodeScaleUpSleepTimeout: 60 * time.Second,
	}

	newClient.initClassLabels()

	return &newClient, nil
}

func (lc *lazyClient) List(ctx context.Context, namespace string) ([]Resources, error) {
	listOptions := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=function", common.NuclioLabelKeyClass),
	}

	result, err := lc.kubeClientSet.ListDeployments(ctx, namespace, listOptions)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to list deployments")
	}

	lc.logger.DebugWithCtx(ctx, "Got deployments", "num", len(result.Items))

	var resources []Resources

	// iterate over items, create a lazy resources
	for _, item := range result.Items {

		// create a lazy resource and append to resources - populating deployment
		resources = append(resources, &lazyResources{
			deployment: &item,
		})
	}

	return resources, nil
}

func (lc *lazyClient) Get(ctx context.Context, namespace string, name string) (Resources, error) {
	var result *appsv1.Deployment
	deploymentName := kube.DeploymentNameFromFunctionName(name)
	result, err := lc.kubeClientSet.GetDeployment(ctx, namespace, deploymentName)
	lc.logger.DebugWithCtx(ctx,
		"Got deployment",
		"namespace", namespace,
		"deploymentName", deploymentName,
		"result", result,
		"err", err)

	// if we didn't find it
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, err
	}

	// create a lazy resources instance, populating deployment
	return &lazyResources{
		deployment: result,
	}, err
}

func (lc *lazyClient) CreateOrUpdate(ctx context.Context,
	function *nuclioio.NuclioFunction) (Resources, error) {
	var err error

	// get labels from the function and add class labels
	functionLabels := lc.getFunctionLabels(function)

	// set a few constants
	functionLabels[common.NuclioResourceLabelKeyFunctionName] = function.Name

	// TODO: remove when versioning is back in
	function.Spec.Version = -1
	function.Spec.Alias = common.FunctionTagLatest
	functionLabels[common.NuclioLabelKeyFunctionVersion] = common.FunctionTagLatest

	resources := lazyResources{}

	matchingAugmentedConfigs, err := lc.getMatchingFunctionAugmentedConfigs(functionLabels)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get matching function augmented configs")
	}

	if len(matchingAugmentedConfigs) > 0 {

		// function augmented configs are a deploy time overlay - they must not leak back into the function CRD,
		// which the caller persists once this call returns, so apply them onto a copy of the function
		if function, err = copyFunction(function); err != nil {
			return nil, errors.Wrap(err, "Failed to copy function before augmenting it")
		}

		for _, augmentedConfig := range matchingAugmentedConfigs {

			// unmarshalling the augmented config onto the function overwrites its environment rather than merging
			// into it, and does so in place - reusing the backing array of the slices it overwrites. detach the
			// environment from the function first, so that it survives untouched and can be merged back in below
			preAugmentationEnv, preAugmentationEnvFrom := function.Spec.Env, function.Spec.EnvFrom
			function.Spec.Env, function.Spec.EnvFrom = nil, nil

			encodedFunctionConfig, err := yaml.Marshal(augmentedConfig.FunctionConfig)
			if err != nil {
				return nil, errors.Wrap(err, "Failed to marshal augmented function config")
			}

			if err := yaml.Unmarshal(encodedFunctionConfig, function); err != nil {
				return nil, errors.Wrap(err, "Failed to join augmented function config into target function")
			}

			// merge the detached environment back in, so that user supplied environment variables survive. the
			// augmented config takes precedence on name collisions, being platform level configuration.
			// NOTE: every other slice field (volumes, sidecars, etc.) is still overlaid element by element, as
			// unmarshalling does it
			function.Spec.Env = common.MergeEnvSlicesInOrder(function.Spec.Env, preAugmentationEnv)
			function.Spec.EnvFrom = common.MergeEnvFromSlices(function.Spec.EnvFrom, preAugmentationEnvFrom)
		}
	}

	// create or update the applicable configMap
	if resources.configMap, err = lc.createOrUpdateConfigMap(ctx, functionLabels, function); err != nil {
		return nil, errors.Wrap(err, "Failed to create/update configMap")
	}

	// create or update the applicable service
	if resources.service, err = lc.createOrUpdateService(ctx, functionLabels, function); err != nil {
		return nil, errors.Wrap(err, "Failed to create/update service")
	}

	// create or update the applicable deployment
	if resources.deployment, err = lc.createOrUpdateDeployment(ctx,
		functionLabels,
		function); err != nil {
		return nil, errors.Wrap(err, "Failed to create/update deployment")
	}

	// create or update the HPA
	if resources.horizontalPodAutoscaler, err = lc.createOrUpdateHorizontalPodAutoscaler(ctx,
		functionLabels,
		function); err != nil {
		return nil, errors.Wrap(err, "Failed to create/update HPA")
	}

	// create or update ingress
	if resources.ingress, err = lc.createOrUpdateIngress(ctx, functionLabels, function); err != nil {
		return nil, errors.Wrap(err, "Failed to create/update ingress")
	}

	// whether to use kubernetes cron job to invoke nuclio function cron trigger
	if lc.platformConfigurationProvider.GetPlatformConfiguration().CronTriggerCreationMode == platformconfig.KubeCronTriggerCreationMode {
		if resources.cronJobs, err = lc.createOrUpdateCronJobs(ctx, functionLabels, function, &resources); err != nil {
			return nil, errors.Wrap(err, "Failed to create cron jobs from cron triggers")
		}
	}

	lc.logger.DebugWithCtx(ctx,
		"Successfully created/updated resources",
		"functionName", function.Name,
		"functionNamespace", function.Namespace)
	return &resources, nil
}

func (lc *lazyClient) UpdatedServiceSelectorWhenScaledFromZero(ctx context.Context,
	function *nuclioio.NuclioFunction) error {
	// get labels from the function and add class labels
	functionLabels := lc.getFunctionLabels(function)

	functionLabels[common.NuclioResourceLabelKeyFunctionName] = function.Name
	functionLabels[common.NuclioLabelKeyFunctionVersion] = common.FunctionTagLatest

	// marshal labels to json
	patchBytes, err := json.Marshal(map[string]interface{}{
		"spec": map[string]interface{}{
			"selector": functionLabels,
		},
	})
	if err != nil {
		return errors.Wrap(err, "Failed to marshal selector when patching service")
	}
	if err := lc.patchService(ctx, function, patchBytes); err != nil {
		return errors.Wrap(err, "Failed to patch service selector")
	}
	return nil
}

func (lc *lazyClient) WaitAvailable(ctx context.Context,
	function *nuclioio.NuclioFunction,
	functionResourcesCreateOrUpdateTimestamp time.Time) (functionconfig.FunctionState, error) {

	lc.logger.DebugWithCtx(ctx,
		"Waiting for function resources to be available",
		"namespace", function.Namespace,
		"functionName", function.Name)

	var deploymentReady bool
	var ingressReady bool
	var timeDeploymentReady time.Time
	var reasonInitContainersNotDone string

	// readiness flag for init containers
	var initContainersDone bool
	if !hasNonSidecarInitContainers(function.Spec.InitContainers) {
		// if there are no regular init containers defined (only native sidecars or none at all),
		// then set to true (so we don't wait for any)
		initContainersDone = true
	}

	counter := 0
	waitMs := 250
	maxWaitMs := resolveReadinessVerifierMaxWaitMs(function)
	readinessVerifierTicker := time.NewTicker(time.Duration(waitMs) * time.Millisecond)
	availableTicker := time.NewTicker(50 * time.Millisecond)

	// cleanup resources once done
	defer readinessVerifierTicker.Stop()
	defer availableTicker.Stop()

	for {
		select {

		// check if context is still OK
		case <-ctx.Done():

			warningEvents := ""
			// for an edge-case where context exceeded deadline/cancelled right when resources got ready
			if initContainersDone && deploymentReady && ingressReady {

				lc.logger.DebugWithCtx(ctx,
					"Function reached availability right when context is cancelled",
					"err", ctx.Err(),
					"namespace", function.Namespace,
					"functionName", function.Name)
				return functionconfig.FunctionStateReady, nil
			}
			if !initContainersDone {
				lc.logger.WarnWithCtx(ctx,
					"Function available wait is cancelled due to context timeout",
					"reason", reasonInitContainersNotDone,
					"err", ctx.Err(),
					"namespace", function.Namespace,
					"functionName", function.Name)
				return functionconfig.FunctionStateUnhealthy, errors.New(fmt.Sprintf("Init containers are not done yet. Reason: %s. Increasing readiness timeout may help", reasonInitContainersNotDone))

			} else {
				// create a new context with timeout to get the last warning events
				k8sCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if lastWarningFromIngress := lc.getFunctionIngressLastWarningEvent(k8sCtx, function); lastWarningFromIngress != "" {
					warningEvents += fmt.Sprintf("Last warning event from ingress: %s \n", lastWarningFromIngress)
				}
				if lastWarningFromDeployment := lc.getFunctionDeploymentOrPodLastWarningEvent(k8sCtx, function); lastWarningFromDeployment != "" {
					warningEvents += fmt.Sprintf("Last warning event from deployment: %s \n", lastWarningFromDeployment)
				}
				cancel()

				lc.logger.WarnWithCtx(ctx,
					"Function available wait is cancelled due to context timeout",
					"err", ctx.Err(),
					"namespace", function.Namespace,
					"functionName", function.Name,
					"warningEvents", warningEvents)
			}
			if warningEvents != "" {
				// return k8s events in the error message
				// later this error is used as a status.message
				return functionconfig.FunctionStateUnhealthy, errors.Wrap(ctx.Err(),
					"Function available wait is cancelled due to context timeout when function wasn't ready yet. Last k8s events: "+warningEvents)
			}
			return functionconfig.FunctionStateUnhealthy, ctx.Err()

		// verify availability
		case <-availableTicker.C:
			if deploymentReady && ingressReady {
				return functionconfig.FunctionStateReady, nil
			}

		// verify function resources readiness
		case <-readinessVerifierTicker.C:
			counter++

			// exponentially wait more next time
			waitMs *= 2
			if waitMs > maxWaitMs {
				waitMs = maxWaitMs
			}
			readinessVerifierTicker.Reset(time.Duration(waitMs) * time.Millisecond)

			// waiting for init containers to be ready
			if !initContainersDone {
				var err error

				initContainersDone, reasonInitContainersNotDone, err = lc.checkFunctionInitContainersDone(ctx, function)
				if err != nil {
					return functionconfig.FunctionStateUnhealthy, errors.Wrap(err, "Function init containers check failed")
				}
				if !initContainersDone {
					lc.logger.DebugWithCtx(ctx,
						"Function init containers are not done yet, continuing",
						"namespace", function.Namespace,
						"name", function.Name,
						"reason", reasonInitContainersNotDone)
					continue
				} else {
					lc.logger.DebugWithCtx(ctx,
						"Function init containers finished successfully",
						"namespace", function.Namespace,
						"name", function.Name)

				}
			}

			// deployment is ready
			// ingress is not yet (being too slow I guess, marking as unhealthy)
			// give ingress 2.5 minutes to be ready - since nginx ingress controller's
			// sync cycle is 1 minute this ensures we'll wait at least 2 cycles.
			// apply fail-fast when user did not ask to wait the full timeout
			if deploymentReady &&
				!ingressReady &&
				time.Since(timeDeploymentReady) >= 150*time.Second &&
				!function.Spec.WaitReadinessTimeoutBeforeFailure {
				lc.logger.WarnWithCtx(ctx,
					"Function deployment is ready while ingress is not yet, stop waiting",
					"namespace", function.Namespace,
					"name", function.Name)

				errMessage := "Function deployment is ready while ingress is not."

				// add last warning event if exists
				if lastEvent := lc.getFunctionIngressLastWarningEvent(ctx, function); lastEvent != "" {
					errMessage += " Last warning event:" + lastEvent
				}
				return functionconfig.FunctionStateUnhealthy, errors.New(errMessage)
			}

			// check deployment readiness
			if !deploymentReady {
				functionState, err := lc.waitFunctionDeploymentReadiness(ctx,
					function,
					functionResourcesCreateOrUpdateTimestamp)

				// HACK - we return with empty function state to indicate a possibly transient error
				if functionState == "" {
					if counter == 1 || counter%5 == 0 {
						if err != nil {
							lc.logger.WarnWithCtx(ctx,
								"Failed to wait for function deployment readiness (probably a transient error)",
								"err", err.Error(),
								"namespace", function.Namespace,
								"name", function.Name)
						}
					}
					continue
				}

				if err != nil {
					errMessage := "Failed to wait for function deployment readiness."

					// add last warning event if exists
					if lastEvent := lc.getFunctionDeploymentOrPodLastWarningEvent(ctx, function); lastEvent != "" {
						errMessage += " Last warning event:" + lastEvent
					}
					return functionState, errors.Wrap(err, errMessage)
				}

				deploymentReady = true
				timeDeploymentReady = time.Now()
				lc.logger.DebugWithCtx(ctx,
					"Function deployment is ready",
					"namespace", function.Namespace,
					"name", function.Name)
			}

			// check ingress readiness
			if !ingressReady {

				// if function have no ingress, assume ready and bail ingress readiness
				if len(functionconfig.GetFunctionIngresses(nuclio.NuclioioToFunctionConfig(function))) == 0 {
					ingressReady = true
					continue
				}

				if err := lc.waitFunctionIngressReadiness(ctx, function); err != nil {
					lc.logger.WarnWithCtx(ctx,
						"Function ingress is not ready yet, continuing",
						"err", err.Error(),
						"namespace", function.Namespace,
						"name", function.Name)
					continue
				}
				lc.logger.DebugWithCtx(ctx,
					"Function ingress is ready",
					"namespace", function.Namespace,
					"name", function.Name)
				ingressReady = true
			}
		}
	}
}

// the DLX holds a request while the function scales from zero, so it should not back off much
func resolveReadinessVerifierMaxWaitMs(function *nuclioio.NuclioFunction) int {
	if function.Status.State == functionconfig.FunctionStateWaitingForScaleResourcesFromZero {
		return 250
	}
	return 2000
}

func (lc *lazyClient) Delete(ctx context.Context, namespace string, name string, deleteOptions metav1.DeleteOptions) error {

	// Delete ingress
	ingressName := kube.IngressNameFromFunctionName(name)
	err := lc.kubeClientSet.DeleteIngress(ctx, namespace, ingressName, deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete ingress")
		}
	} else {
		lc.logger.DebugWithCtx(ctx, "Deleted ingress", "namespace", namespace, "ingressName", ingressName)
	}

	// Delete HPA if exists
	hpaName := kube.HPANameFromFunctionName(name)
	err = lc.kubeClientSet.DeleteHorizontalPodAutoscaler(ctx, namespace, hpaName, deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete HPA")
		}
	} else {
		lc.logger.DebugWithCtx(ctx, "Deleted HPA", "namespace", namespace, "hpaName", hpaName)
	}

	// Delete Service if exists
	serviceName := kube.ServiceNameFromFunctionName(name)
	err = lc.kubeClientSet.DeleteService(ctx, namespace, serviceName, deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete service")
		}
	} else {
		lc.logger.DebugWithCtx(ctx, "Deleted service", "namespace", namespace, "serviceName", serviceName)
	}

	// Delete Secrets if exist
	if err := lc.deleteFunctionSecrets(ctx, name, namespace); err != nil {
		return errors.Wrap(err, "Failed to delete function secrets")
	}

	// Delete function k8s CronJobs before the Deployment so they cannot spawn new
	// Jobs/Pods while we are tearing down the function's workload resources.
	// CronJobs are not owned by the Deployment, so cascade does not remove them.
	if lc.platformConfigurationProvider.GetPlatformConfiguration().
		CronTriggerCreationMode == platformconfig.KubeCronTriggerCreationMode {
		if err := lc.deleteCronJobs(ctx, name, namespace); err != nil && !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete function cron jobs")
		}
	}

	// Delete Deployment if exists
	deploymentName := kube.DeploymentNameFromFunctionName(name)
	err = lc.kubeClientSet.DeleteDeployment(ctx, namespace, deploymentName, deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete deployment")
		}
	} else {
		lc.logger.DebugWithCtx(ctx,
			"Deleted deployment",
			"namespace", namespace,
			"deploymentName", deploymentName)
	}

	// When a custom grace period is set (e.g. project deletion), delete ReplicaSets and pods
	// explicitly so the overridden GracePeriodSeconds applies to actual pod termination.
	// Deployment cascade does not propagate GracePeriodSeconds to pods, and the ReplicaSet
	// must be removed first to prevent it from recreating pods we delete.
	if deleteOptions.GracePeriodSeconds != nil {
		if err = lc.deleteFunctionReplicaSets(ctx, name, namespace); err != nil && !apierrors.IsNotFound(err) {
			lc.logger.WarnWith("Failed to delete function replica sets",
				"namespace", namespace, "name", name, "err", err.Error())
		}
		if err = lc.deleteFunctionPods(ctx, name, namespace, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
			lc.logger.WarnWith("Failed to delete function pods",
				"namespace", namespace, "name", name, "err", err.Error())
		}
	}

	// Delete configMap if exists
	configMapName := kube.ConfigMapNameFromFunctionName(name)
	err = lc.kubeClientSet.DeleteConfigMap(ctx, namespace, configMapName, deleteOptions)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "Failed to delete configMap")
		}
	} else {
		lc.logger.DebugWithCtx(ctx,
			"Deleted configMap",
			"namespace", namespace,
			"configMapName", configMapName)
	}

	// Delete function events
	if err = lc.deleteFunctionEvents(ctx, name, namespace); err != nil {
		return errors.Wrap(err, "Failed to delete function events")
	}

	lc.logger.DebugWithCtx(ctx, "Deleted deployed function", "namespace", namespace, "name", name)
	return nil
}

// SetPlatformConfigurationProvider sets the provider of the platform configuration for any future access
func (lc *lazyClient) SetPlatformConfigurationProvider(platformConfigurationProvider PlatformConfigurationProvider) {
	lc.platformConfigurationProvider = platformConfigurationProvider
}

func (lc *lazyClient) waitFunctionIngressReadiness(ctx context.Context,
	function *nuclioio.NuclioFunction) error {

	functionIngresses, err := lc.kubeClientSet.GetIngress(
		ctx,
		function.Namespace,
		kube.IngressNameFromFunctionName(function.Name))
	if err != nil {
		return errors.Wrap(err, "Failed to get function ingresses")
	}

	for _, ingress := range functionIngresses.Status.LoadBalancer.Ingress {
		if ingress.IP != "" || ingress.Hostname != "" {
			lc.logger.DebugWithCtx(ctx,
				"Found at least one populated ingress, ingress is ready",
				"functionName", function.Name,
				"functionNamespace", function.Namespace,
				"ingress", ingress)
			return nil
		}
	}

	return errors.New("Function ingress is not ready yet")
}

func (lc *lazyClient) waitFunctionDeploymentReadiness(ctx context.Context,
	function *nuclioio.NuclioFunction,
	functionResourcesCreateOrUpdateTimestamp time.Time) (functionconfig.FunctionState, error) {

	// get the deployment. if it doesn't exist yet, retry a bit later
	functionDeployment, err := lc.getFunctionDeployment(ctx, function)

	if err != nil {
		return "", errors.Wrap(err, "Failed to get function deployment")
	}

	// find the condition whose type is Available - that's the one we want to examine
	for _, deploymentCondition := range functionDeployment.Status.Conditions {

		// when we find the right condition, check its Status to see if it's true.
		// a DeploymentCondition whose Type == Available and Status == True means the deployment is available
		if deploymentCondition.Type == appsv1.DeploymentAvailable {
			available := deploymentCondition.Status == v1.ConditionTrue

			if available && functionDeployment.Status.UnavailableReplicas == 0 {

				// during a rolling update, pods of the previous revision keep the deployment available,
				// so make sure the new revision has fully replaced them
				rolloutIncompleteReason := resolveDeploymentRolloutIncompleteReason(functionDeployment)
				if rolloutIncompleteReason == "" {
					lc.logger.DebugWithCtx(ctx,
						"Deployment is available",
						"reason", deploymentCondition.Reason,
						"functionName", function.Name)
					return functionconfig.FunctionStateReady, nil
				}

				lc.logger.DebugWithCtx(ctx,
					"Deployment rollout is not complete yet",
					"reason", rolloutIncompleteReason,
					"functionName", function.Name)
				break
			}

			lc.logger.DebugWithCtx(ctx,
				"Deployment not available yet",
				"reason", deploymentCondition.Reason,
				"unavailableReplicas", functionDeployment.Status.UnavailableReplicas,
				"functionName", function.Name)

			// we found the condition, wasn't available
			break
		}
	}

	// avoid fail-fast when user explicitly asks to wait for function readiness timeout
	if !function.Spec.WaitReadinessTimeoutBeforeFailure {

		// get the deployment pods. if it doesn't exist yet, retry a bit later
		podsList, err := lc.kubeClientSet.ListPods(ctx, function.Namespace, metav1.ListOptions{
			LabelSelector: common.CompileListFunctionPodsLabelSelector(function.Name),
		})
		if err != nil {
			return "", errors.Wrap(err, "Failed to list function pods")
		}

		// fail-fast mechanism
		if failedStatus, err := lc.resolveFailFast(ctx,
			podsList,
			functionResourcesCreateOrUpdateTimestamp); err != nil {
			return failedStatus, errors.Wrapf(err, "NuclioFunction deployment failed")
		}
	}

	return "", errors.New("Function deployment is not ready yet")
}

// resolveDeploymentRolloutIncompleteReason returns why the deployment's latest revision is not yet the only one
// serving, or an empty string once the rollout is complete
func resolveDeploymentRolloutIncompleteReason(deployment *appsv1.Deployment) string {
	desiredReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		desiredReplicas = *deployment.Spec.Replicas
	}

	switch {
	case deployment.Status.ObservedGeneration < deployment.Generation:
		return fmt.Sprintf("Deployment generation %d was not observed yet (observed: %d)",
			deployment.Generation,
			deployment.Status.ObservedGeneration)
	case deployment.Status.UpdatedReplicas != desiredReplicas:
		return fmt.Sprintf("Updated replicas: %d, desired: %d",
			deployment.Status.UpdatedReplicas,
			desiredReplicas)
	case deployment.Status.Replicas != deployment.Status.UpdatedReplicas:
		return fmt.Sprintf("Replicas of a previous revision are still running. Replicas: %d, updated: %d",
			deployment.Status.Replicas,
			deployment.Status.UpdatedReplicas)
	case deployment.Status.AvailableReplicas != deployment.Status.UpdatedReplicas:
		return fmt.Sprintf("Updated replicas are not all available. Available: %d, updated: %d",
			deployment.Status.AvailableReplicas,
			deployment.Status.UpdatedReplicas)
	}
	return ""
}

// getFunctionDeployment returns function's deployment
func (lc *lazyClient) getFunctionDeployment(ctx context.Context, function *nuclioio.NuclioFunction) (*appsv1.Deployment, error) {
	return lc.kubeClientSet.GetDeployment(ctx, function.Namespace, kube.DeploymentNameFromFunctionName(function.Name))
}

// isNativeSidecarContainer checks if an init container is a Kubernetes native sidecar container.
// Native sidecar containers are init containers with restartPolicy set to Always.
// They run continuously alongside the main container and should not be waited for to complete.
func isNativeSidecarContainer(container *v1.Container) bool {
	return container.RestartPolicy != nil && *container.RestartPolicy == v1.ContainerRestartPolicyAlways
}

// hasNonSidecarInitContainers checks if there are any regular init containers (non-sidecar)
// that we need to wait for to complete.
func hasNonSidecarInitContainers(initContainers []*v1.Container) bool {
	for _, container := range initContainers {
		if !isNativeSidecarContainer(container) {
			return true
		}
	}
	return false
}

// getInitContainerByName finds an init container by name from the spec.
func getInitContainerByName(initContainers []*v1.Container, name string) *v1.Container {
	for _, container := range initContainers {
		if container.Name == name {
			return container
		}
	}
	return nil
}

// checkFunctionInitContainersDone checks that all function init containers are in terminated status
// returns (IsDone, reasonNotDone, error)
// Possible combinations and their meaning:
// (true, "", nil) - all init containers are terminated with 0 exit code, we can proceed to other checks
// (false, notDoneReason, nil) - some init containers are still waiting/running OR required number of pods hasn't been created yet, so need to wait
// (false, "", err) - we can stop waiting here since something is broken, so function won't be successfully started
// (true, err) - impossible
// Note: Native sidecar containers (init containers with restartPolicy: Always) are skipped as they
// are designed to run continuously alongside the main container.
func (lc *lazyClient) checkFunctionInitContainersDone(ctx context.Context, function *nuclioio.NuclioFunction) (bool, string, error) {
	functionDeployment, err := lc.getFunctionDeployment(ctx, function)
	if err != nil {
		return false, "", err
	}

	notDoneReason := ""

	// deployment doesn't exist yet
	if functionDeployment == nil {
		notDoneReason = "deployment doesn't exist yet"
		return false, notDoneReason, nil
	}

	// if no regular init containers are defined (only native sidecars or none at all), or replicas is 0, skip
	if !hasNonSidecarInitContainers(function.Spec.InitContainers) || functionDeployment.Spec.Replicas == nil {
		return true, "", nil
	}

	functionPods, err := lc.getFunctionPods(ctx, function)
	if err != nil {
		return false, "", err
	}
	// since we are here, it means that we have already checked that the expected number of pods isn't zero
	// so at least one is expected
	if functionPods == nil {
		return false, "", errors.New(fmt.Sprintf("Couldn't find any pods for function %s", function.Name))
	}

	// checking that the number of pods is equal to expected replicas, otherwise checking init container
	// statuses doesn't make sense; need to wait more time
	if *functionDeployment.Spec.Replicas != int32(len(functionPods.Items)) {
		notDoneReason = fmt.Sprintf("Not all pod replicas are deployed yet. Expected replicas: %d. Actual replicas: %d",
			*functionDeployment.Spec.Replicas,
			len(functionPods.Items))
		return false, notDoneReason, nil
	}

	// going through each pod's init containers and check that they all were terminated with exit code 0
	// Note: native sidecar containers (restartPolicy: Always) are skipped as they run continuously
	for _, pod := range functionPods.Items {
		for _, initContainerStatus := range pod.Status.InitContainerStatuses {
			// Skip native sidecar containers - they are meant to run continuously
			initContainerSpec := getInitContainerByName(function.Spec.InitContainers, initContainerStatus.Name)
			if initContainerSpec != nil && isNativeSidecarContainer(initContainerSpec) {
				continue
			}

			switch {
			case initContainerStatus.State.Terminated != nil:
				if initContainerStatus.State.Terminated.ExitCode == 0 {
					continue
				} else {
					errorMessage := fmt.Sprintf("Init container has been terminated"+
						"with non zero error code. ExitCode: %d. Reason %s",
						initContainerStatus.State.Terminated.ExitCode,
						initContainerStatus.State.Terminated.Reason,
					)
					// if init container is terminated, but exit with non-zero exit code, then we check
					// pod's restart policy and if it's `Never`, we exit with error; otherwise we wait
					if pod.Spec.RestartPolicy == v1.RestartPolicyNever {
						return false, "", errors.New(errorMessage)
					} else {
						notDoneReason = fmt.Sprintf("Init container %s has failed with non-zero code, "+
							"but it will be restarted", initContainerStatus.Name)
						return false, notDoneReason, nil
					}
				}
			case initContainerStatus.State.Running != nil:
				notDoneReason = fmt.Sprintf("Init container %s is still running", initContainerStatus.Name)
				return false, notDoneReason, nil
			case initContainerStatus.State.Waiting != nil:
				notDoneReason = fmt.Sprintf("Init container %s hasn't started yet", initContainerStatus.Name)
				return false, notDoneReason, nil
			}

		}
	}
	return true, "", nil
}

func (lc *lazyClient) getFunctionPods(ctx context.Context,
	function *nuclioio.NuclioFunction) (*v1.PodList, error) {
	labelSelector := common.CompileListFunctionPodsLabelSelector(function.Name)
	if functionPods, err := lc.kubeClientSet.ListPods(ctx, function.Namespace, metav1.ListOptions{
		LabelSelector: labelSelector,
	}); err == nil {
		return functionPods, nil
	} else {
		return nil, errors.Wrap(err, "Failed to get function deployment's pods")
	}
}

// getFunctionDeploymentOrPodLastWarningEvent returns the latest warning event message
// for the function's associated Deployment object, or its pods if Deployment has none.
func (lc *lazyClient) getFunctionDeploymentOrPodLastWarningEvent(ctx context.Context, function *nuclioio.NuclioFunction) string {
	deploymentName := kube.DeploymentNameFromFunctionName(function.Name)

	// Try to get Deployment warning first
	warning := lc.getLastWarningEventForKindAndName(ctx, function.Namespace, "Deployment", deploymentName)
	if warning != "" {
		return warning
	}

	// If no deployment warning, check pods
	if podLastEvent := lc.getLastWarningEventForFunctionPods(ctx, function); podLastEvent != "" {
		return podLastEvent
	}
	return ""
}

// getFunctionIngressLastWarningEvent returns the latest warning event message
// for the function's associated Ingress object, if any exist.
func (lc *lazyClient) getFunctionIngressLastWarningEvent(ctx context.Context, function *nuclioio.NuclioFunction) string {
	return lc.getLastWarningEventForKindAndName(
		ctx,
		function.Namespace,
		"Ingress",
		kube.IngressNameFromFunctionName(function.Name),
	)
}

// getLastWarningEventForFunctionPods returns the latest warning event for any pod
// belonging to the given function (based on function labels).
func (lc *lazyClient) getLastWarningEventForFunctionPods(ctx context.Context, function *nuclioio.NuclioFunction) string {
	pods, err := lc.kubeClientSet.ListPods(ctx, function.Namespace, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, function.Name),
	})

	if err != nil || len(pods.Items) == 0 {
		return ""
	}

	for _, pod := range pods.Items {
		if event := lc.getLastWarningEventForKindAndName(ctx, function.Namespace, "Pod", pod.Name); event != "" {
			// We don't have the timestamp here, but since it's one per pod,
			// returning the first found is sufficient for this use case.
			return event
		}
	}
	return ""
}

// getLastWarningEventForKindAndName fetches the latest Kubernetes Warning event message
// for a specific object (identified by kind and name) within the given namespace.
func (lc *lazyClient) getLastWarningEventForKindAndName(ctx context.Context, namespace, kind, name string) string {
	// Build field selector to query only events related to the specific object
	fieldSelector := fmt.Sprintf("involvedObject.kind=%s,involvedObject.name=%s", kind, name)

	// Retrieve the list of events associated with the object
	events, err := lc.kubeClientSet.ListEvents(ctx, namespace, metav1.ListOptions{
		FieldSelector: fieldSelector,
	})
	if err != nil {
		lc.logger.WarnWithCtx(ctx, "Failed to list events",
			"component", strings.ToLower(kind),
			"name", name,
			"err", err)
		return ""
	}

	// Iterate in reverse to find the most recent Warning event
	for i := len(events.Items) - 1; i >= 0; i-- {
		if events.Items[i].Type == v1.EventTypeWarning {
			return events.Items[i].Message
		}
	}

	// No Warning events found
	return ""
}

func (lc *lazyClient) createOrUpdateCronJobs(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	resources Resources) ([]*batchv1.CronJob, error) {
	var cronJobs []*batchv1.CronJob
	var suspendCronJobs bool

	// if function was paused - suspend all cron jobs
	if function.Spec.Disable {
		suspendCronJobs = true
	}

	cronTriggerCronJobs, err := lc.createOrUpdateCronTriggerCronJobs(ctx, functionLabels, function, resources, suspendCronJobs)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create cron trigger cron jobs")
	}

	cronJobs = append(cronJobs, cronTriggerCronJobs...)
	return cronJobs, nil
}

// create cron triggers as k8s cron jobs instead of creating them inside the processor
// these k8s cron jobs will invoke the function's default http trigger on their schedule/interval
// this will enable using the scale to zero functionality of http triggers for cron triggers
func (lc *lazyClient) createOrUpdateCronTriggerCronJobs(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	resources Resources,
	suspendCronJobs bool) ([]*batchv1.CronJob, error) {
	var cronJobs []*batchv1.CronJob

	cronTriggers := functionconfig.GetTriggersByKind(function.Spec.Triggers, "cron")

	// first, remove all cron-trigger-cron-jobs that are irrelevant - exists but doesn't appear on function spec (removed on update)
	if err := lc.deleteRemovedCronTriggersCronJob(ctx, functionLabels, function, cronTriggers); err != nil {
		return nil, errors.Wrap(err, "Failed to delete removed cron triggers cron job")
	}

	for triggerName, cronTrigger := range cronTriggers {
		cronJobSpec, err := lc.generateCronTriggerCronJobSpec(ctx, functionLabels, function, resources, cronTrigger)
		if err != nil {
			return nil, errors.Wrapf(err, "Failed to generate cron job spec from cron trigger. Trigger name: %s", triggerName)
		}

		extraMetaLabels := labels.Set{
			common.NuclioLabelKeyComponent:               "cron-trigger",
			common.NuclioLabelKeyFunctionCronTriggerName: triggerName,
		}
		cronJob, err := lc.createOrUpdateCronJob(ctx,
			functionLabels,
			extraMetaLabels,
			function,
			triggerName,
			cronJobSpec,
			suspendCronJobs)
		if err != nil {

			go func() {
				if deleteCronJobsErr := lc.deleteCronJobs(ctx, function.Name, function.Namespace); deleteCronJobsErr != nil {
					lc.logger.WarnWithCtx(ctx, "Failed to delete cron jobs on cron job creation failure",
						"deleteCronJobsErr", deleteCronJobsErr)
				}
			}()

			return nil, errors.Wrapf(err, "Failed to create/update cron job for trigger: %s", triggerName)
		}

		cronJobs = append(cronJobs, cronJob)
	}

	return cronJobs, nil
}

// delete every cron-trigger-cron-job of the function that has been removed from the function's triggers
func (lc *lazyClient) deleteRemovedCronTriggersCronJob(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	newCronTriggers map[string]functionconfig.Trigger) error {

	// make a list of all the new cron trigger cron job names
	var newCronTriggerNames []string
	for newCronTriggerName := range newCronTriggers {
		newCronTriggerNames = append(newCronTriggerNames, newCronTriggerName)
	}

	cronTriggerInNewCronTriggers, err := lc.compileCronTriggerNotInSliceLabels(newCronTriggerNames)
	if err != nil {
		return errors.Wrap(err, "Failed to compile cron trigger not in slice labels")
	}

	// retrieve all the cron jobs that aren't inside the new cron triggers, so they can be deleted
	cronJobsToDelete, err := lc.kubeClientSet.ListCronJobs(ctx, function.Namespace, metav1.ListOptions{
		LabelSelector: lc.compileCronTriggerLabelSelector(function.Name, cronTriggerInNewCronTriggers),
	})
	if err != nil {
		return errors.Wrap(err, "Failed to list cron jobs")
	}

	// if there's none to delete return
	if len(cronJobsToDelete.Items) == 0 {
		return nil
	}

	lc.logger.DebugWithCtx(ctx,
		"Deleting removed cron trigger cron job",
		"cronJobsToDelete", cronJobsToDelete)

	errGroup, _ := errgroup.WithContext(ctx, lc.logger)
	for _, cronJobToDelete := range cronJobsToDelete.Items {
		cronJobToDelete := cronJobToDelete
		errGroup.Go("DeleteCronTrigger", func() error {

			// delete this removed cron trigger cron job
			err := lc.kubeClientSet.DeleteCronJob(ctx, function.Namespace, cronJobToDelete.Name, metav1.DeleteOptions{})

			if err != nil {
				return errors.Wrapf(err, "Failed to delete removed cron trigger cron job: %s", cronJobToDelete.Name)
			}

			return nil
		})
	}

	return errGroup.Wait()
}

// as a closure so resourceExists can update
func (lc *lazyClient) createOrUpdateResource(ctx context.Context,
	resourceName string,
	getResource func() (interface{}, error),
	resourceIsDeleting func(interface{}) bool,
	createResource func() (interface{}, error),
	updateResource func(interface{}) (interface{}, error)) (interface{}, error) {

	var resource interface{}
	var err error

	updateDeadline := time.Now().Add(2 * time.Minute)

	for {
		waitingForDeletionDeadline := time.Now().Add(1 * time.Minute)

		// get the resource until it's not deleting
		for {

			// get resource will return the resource
			resource, err = getResource()

			// if the resource is deleting, wait for it to complete deleting
			if err == nil && resourceIsDeleting(resource) {
				lc.logger.DebugWithCtx(ctx, "Resource is deleting, waiting", "name", resourceName)

				// we need to wait a bit and try again
				time.Sleep(1 * time.Second)

				// if we passed the deadline
				if time.Now().After(waitingForDeletionDeadline) {
					return nil, errors.New("Timed out waiting for service to delete")
				}

			} else {

				// there was either an error or the resource exists and is not being deleted
				break
			}
		}

		// if there's an error
		if err != nil {

			// bail if error is not "not found"
			if !apierrors.IsNotFound(err) {
				return nil, errors.Wrapf(err, "Failed to get resource")
			}

			// create the resource
			resource, err = createResource()
			if err != nil {
				if !apierrors.IsAlreadyExists(err) {
					return nil, errors.Wrap(err, "Failed to create resource")
				}

				// this case could happen if several controllers are running in parallel. (may happen on rolling upgrade of the controller)
				lc.logger.WarnWithCtx(ctx, "Got \"resource already exists\" error on creation. Retrying (Perhaps more than 1 controller is running?)",
					"name", resourceName,
					"err", err.Error())
				continue
			}

			lc.logger.DebugWithCtx(ctx, "Resource created", "name", resourceName)
			return resource, nil
		}

		resource, err = updateResource(resource)
		if err != nil {

			// if there was an error and it wasn't conflict - there was an error. Bail
			if !apierrors.IsConflict(err) {
				return nil, errors.Wrapf(err, "Failed to update resource")
			}

			// if we passed the deadline
			if time.Now().After(updateDeadline) {
				return nil, errors.Errorf("Timed out updating resource: %s", resourceName)
			}

			lc.logger.DebugWithCtx(ctx, "Got conflict while trying to update resource. Retrying", "name", resourceName)
			continue
		}

		lc.logger.DebugWithCtx(ctx, "Resource updated", "name", resourceName)
		return resource, nil
	}
}

func (lc *lazyClient) createOrUpdateConfigMap(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (*v1.ConfigMap, error) {

	getConfigMap := func() (interface{}, error) {
		return lc.kubeClientSet.GetConfigMap(
			ctx,
			function.Namespace,
			kube.ConfigMapNameFromFunctionName(function.Name))
	}

	configMapIsDeleting := func(resource interface{}) bool {
		return (resource).(*v1.ConfigMap).DeletionTimestamp != nil
	}

	createConfigMap := func() (interface{}, error) {
		configMap := v1.ConfigMap{}
		if err := lc.populateConfigMap(functionLabels, function, &configMap); err != nil {
			return nil, errors.Wrap(err, "Failed to populate configMap")
		}

		return lc.kubeClientSet.CreateConfigMap(ctx, function.Namespace, &configMap)
	}

	updateConfigMap := func(resource interface{}) (interface{}, error) {
		configMap := resource.(*v1.ConfigMap)

		// update existing
		if err := lc.populateConfigMap(functionLabels, function, configMap); err != nil {
			return nil, errors.Wrap(err, "Failed to populate configMap")
		}

		return lc.kubeClientSet.UpdateConfigMap(ctx, function.Namespace, configMap)
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"configMap",
		getConfigMap,
		configMapIsDeleting,
		createConfigMap,
		updateConfigMap)

	if err != nil {
		return nil, err
	}

	return resource.(*v1.ConfigMap), err
}

func (lc *lazyClient) createOrUpdateService(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (*v1.Service, error) {

	getService := func() (interface{}, error) {
		return lc.kubeClientSet.GetService(ctx, function.Namespace, kube.ServiceNameFromFunctionName(function.Name))
	}

	serviceIsDeleting := func(resource interface{}) bool {
		return (resource).(*v1.Service).DeletionTimestamp != nil
	}

	createService := func() (interface{}, error) {
		spec := v1.ServiceSpec{}
		if err := lc.populateServiceSpec(ctx, functionLabels, function, &spec); err != nil {
			return nil, errors.Wrap(err, "Failed to populate service spec")
		}

		return lc.kubeClientSet.CreateService(ctx,
			function.Namespace,
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      kube.ServiceNameFromFunctionName(function.Name),
					Namespace: function.Namespace,
					Labels:    functionLabels,
				},
				Spec: spec,
			})
	}

	updateService := func(resource interface{}) (interface{}, error) {
		service := resource.(*v1.Service)

		// update existing
		service.Labels = functionLabels
		if err := lc.populateServiceSpec(ctx, functionLabels, function, &service.Spec); err != nil {
			return nil, errors.Wrap(err, "Failed to populate service spec")
		}

		return lc.kubeClientSet.UpdateService(ctx, function.Namespace, service)
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"service",
		getService,
		serviceIsDeleting,
		createService,
		updateService)

	if err != nil {
		return nil, err
	}

	return resource.(*v1.Service), err
}

func (lc *lazyClient) patchService(ctx context.Context, function *nuclioio.NuclioFunction, patchBytes []byte) error {
	if _, err := lc.kubeClientSet.PatchService(ctx,
		function.Namespace,
		kube.ServiceNameFromFunctionName(function.Name),
		types.StrategicMergePatchType,
		patchBytes,
	); err != nil {
		return errors.Wrap(err, "Failed to patch service")
	}
	return nil
}

func (lc *lazyClient) createOrUpdateDeployment(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (*appsv1.Deployment, error) {

	// to make sure the pod re-pulls the image, we need to specify a unique string here
	podAnnotations, err := lc.getPodAnnotations(function)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get pod annotations")
	}

	replicas := function.GetComputedReplicas()
	if replicas != nil {
		lc.logger.DebugWithCtx(ctx,
			"Got replicas",
			"replicas", *replicas,
			"functionName", function.Name)
	}
	deploymentAnnotations, err := lc.getDeploymentAnnotations(function)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get function annotations")
	}

	// get volumes and volumeMounts from configuration
	volumes, volumeMounts, err := lc.getFunctionVolumeAndMounts(ctx, function)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get function volumes and mounts")
	}

	getDeployment := func() (interface{}, error) {
		return lc.kubeClientSet.GetDeployment(ctx, function.Namespace, kube.DeploymentNameFromFunctionName(function.Name))
	}

	deploymentIsDeleting := func(resource interface{}) bool {
		return (resource).(*appsv1.Deployment).DeletionTimestamp != nil
	}

	var imagePullSecretRefs []v1.LocalObjectReference
	for _, secretName := range function.Status.EnrichedImagePullSecrets {
		imagePullSecretRefs = append(imagePullSecretRefs, v1.LocalObjectReference{Name: secretName})
	}

	createDeployment := func() (interface{}, error) {
		method := createDeploymentResourceMethod
		container := v1.Container{Name: common.FunctionContainerName}
		lc.populateDeploymentContainer(ctx, functionLabels, function, &container)
		container.VolumeMounts = volumeMounts

		deploymentSpec := appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: functionLabels,
			},
			Replicas: replicas,
			Template: v1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name:        kube.PodNameFromFunctionName(function.Name),
					Namespace:   function.Namespace,
					Labels:      functionLabels,
					Annotations: podAnnotations,
				},
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						container,
					},
					Volumes:            volumes,
					ServiceAccountName: function.Status.EnrichedServiceAccount,
					SecurityContext:    function.Spec.SecurityContext,
					Affinity:           function.Spec.Affinity,
					Tolerations:        function.Spec.Tolerations,
					NodeSelector:       function.Status.EnrichedNodeSelector,
					NodeName:           function.Spec.NodeName,
					PriorityClassName:  function.Spec.PriorityClassName,
					PreemptionPolicy:   function.Spec.PreemptionPolicy,
					HostIPC:            function.Spec.HostIPC,
					RuntimeClassName:   function.Spec.RuntimeClassName,
				},
			},
		}

		deploymentSpec.Template.Spec.ImagePullSecrets = imagePullSecretRefs

		if err := lc.populateSupplementaryContainers(ctx, function, &deploymentSpec, volumeMounts); err != nil {
			return nil, errors.Wrap(err, "Failed to populate supplementary containers")
		}

		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        kube.DeploymentNameFromFunctionName(function.Name),
				Namespace:   function.Namespace,
				Labels:      lc.getDeploymentLabels(functionLabels),
				Annotations: deploymentAnnotations,
			},
			Spec: deploymentSpec,
		}

		// enrich deployment spec with default fields that were passed inside the platform configuration
		if err := lc.enrichDeploymentFromPlatformConfiguration(function, deployment, method); err != nil {
			return nil, err
		}

		// done after the enrichment, which may add labels to the selector that the pod template must have too, and
		// whose pod template labels win over the defaults
		lc.addDefaultFunctionPodLabels(deployment, functionLabels)
		return lc.kubeClientSet.CreateDeployment(ctx, function.Namespace, deployment)
	}

	updateDeployment := func(resource interface{}) (interface{}, error) {
		deployment := resource.(*appsv1.Deployment)
		method := updateDeploymentResourceMethod

		// If we got nil replicas it means leave as is (in order to prevent unwanted scale down)
		// but need to make sure the current replicas is not less than the min replicas
		if replicas == nil {
			minReplicas := function.GetComputedMinReplicas()
			maxReplicas := function.GetComputedMaxReplicas()
			deploymentReplicas := deployment.Status.Replicas
			lc.logger.DebugWithCtx(ctx,
				"Verifying current replicas not lower than minReplicas or higher than max",
				"functionName", function.Name,
				"maxReplicas", maxReplicas,
				"minReplicas", minReplicas,
				"deploymentReplicas", deploymentReplicas)
			switch {
			case deploymentReplicas > maxReplicas:
				replicas = &maxReplicas
			case deploymentReplicas < minReplicas:
				replicas = &minReplicas
			default:

				// if we're within the valid range - and want to leave as is (since replicas == nil) - use current value
				// NOTE: since we're using the existing deployment (given by our get function) ResourceVersion is set
				// meaning the update will fail with conflict if something has changed in the meanwhile (e.g. HPA
				// changed the replicas count) - retry is handled by the createOrUpdateResource wrapper
				replicas = &deploymentReplicas

			}
		}

		// done before the annotations, which record the default labels to remove, are replaced
		lc.removeDefaultFunctionPodLabels(deployment)

		// existing Deployments predate the component label, so set it here too; only this key, as the
		// update path leaves the other Deployment labels untouched
		if deployment.Labels == nil {
			deployment.Labels = map[string]string{}
		}
		deployment.Labels[common.KubernetesLabelKeyComponent] = common.NuclioLabelValueFunctionComponent

		deployment.Annotations = deploymentAnnotations
		deployment.Spec.Replicas = replicas
		deployment.Spec.Template.Annotations = podAnnotations
		lc.populateDeploymentContainer(ctx, functionLabels, function, &deployment.Spec.Template.Spec.Containers[0])
		deployment.Spec.Template.Spec.Volumes = volumes
		deployment.Spec.Template.Spec.Containers[0].VolumeMounts = volumeMounts
		deployment.Spec.Template.Spec.SecurityContext = function.Spec.SecurityContext

		if function.Status.EnrichedServiceAccount != "" {
			deployment.Spec.Template.Spec.ServiceAccountName = function.Status.EnrichedServiceAccount
		}

		deployment.Spec.Template.Spec.Tolerations = function.Spec.Tolerations
		deployment.Spec.Template.Spec.Affinity = function.Spec.Affinity
		deployment.Spec.Template.Spec.NodeSelector = function.Status.EnrichedNodeSelector
		deployment.Spec.Template.Spec.NodeName = function.Spec.NodeName
		deployment.Spec.Template.Spec.PriorityClassName = function.Spec.PriorityClassName
		deployment.Spec.Template.Spec.PreemptionPolicy = function.Spec.PreemptionPolicy
		deployment.Spec.Template.Spec.RuntimeClassName = function.Spec.RuntimeClassName

		deployment.Spec.Template.Spec.ImagePullSecrets = imagePullSecretRefs

		if err := lc.populateSupplementaryContainers(ctx, function, &deployment.Spec, volumeMounts); err != nil {
			return nil, errors.Wrap(err, "Failed to populate supplementary containers")
		}

		// enrich deployment spec with default fields that were passed inside the platform configuration
		// performed on update too, in case the platform config has been modified after the creation of this deployment
		if err := lc.enrichDeploymentFromPlatformConfiguration(function, deployment, method); err != nil {
			return nil, err
		}

		// done after the enrichment, as on create
		lc.addDefaultFunctionPodLabels(deployment, functionLabels)
		return lc.kubeClientSet.UpdateDeployment(ctx, function.Namespace, deployment)
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"deployment",
		getDeployment,
		deploymentIsDeleting,
		createDeployment,
		updateDeployment)

	if err != nil {
		return nil, err
	}

	return resource.(*appsv1.Deployment), err
}

func (lc *lazyClient) populateSupplementaryContainers(ctx context.Context,
	function *nuclioio.NuclioFunction,
	deploymentSpec *appsv1.DeploymentSpec,
	volumeMounts []v1.VolumeMount) error {

	// create init containers if provided
	if len(function.Spec.InitContainers) > 0 {
		deploymentSpec.Template.Spec.InitContainers = make([]v1.Container, 0, len(function.Spec.InitContainers))
		for _, initContainer := range function.Spec.InitContainers {
			lc.logger.DebugWithCtx(ctx,
				"Creating init container",
				"functionName", function.Name,
				"initContainer", initContainer.Name)
			lc.platformConfigurationProvider.GetPlatformConfiguration().EnrichSupplementaryContainerResources(ctx,
				lc.logger,
				&initContainer.Resources)
			initContainer.VolumeMounts = volumeMounts

			deploymentSpec.Template.Spec.InitContainers = append(deploymentSpec.Template.Spec.InitContainers, *initContainer)
		}
	}

	// remove the sidecar containers from the container list if any, and keep the first container
	// we will add the sidecars later
	deploymentSpec.Template.Spec.Containers = deploymentSpec.Template.Spec.Containers[:1]

	// create sidecars if provided
	for _, sidecarSpec := range function.Spec.Sidecars {
		lc.logger.DebugWithCtx(ctx,
			"Creating sidecar container",
			"functionName", function.Name,
			"sidecarName", sidecarSpec.Name)
		lc.platformConfigurationProvider.GetPlatformConfiguration().EnrichSupplementaryContainerResources(ctx,
			lc.logger,
			&sidecarSpec.Resources)
		sidecarSpec.VolumeMounts = volumeMounts

		deploymentSpec.Template.Spec.Containers = append(deploymentSpec.Template.Spec.Containers, *sidecarSpec)
	}
	if lc.functionAuthenticationEnabled(function) {
		if err := lc.injectAuthProxySidecar(ctx, function, deploymentSpec, volumeMounts); err != nil {
			return errors.Wrap(err, "Failed to inject auth-proxy sidecar")
		}
	}

	return nil
}

// functionAuthenticationEnabled reports whether the auth-proxy sidecar should be injected in front of the
// function: gated by the platform-wide feature flag AND the function's HTTP trigger declaring a
// function-level authenticationMode (anything other than none/unset).
func (lc *lazyClient) functionAuthenticationEnabled(function *nuclioio.NuclioFunction) bool {
	if !lc.platformConfigurationProvider.GetPlatformConfiguration().IsFunctionAuthenticationEnabled() {
		return false
	}

	// a malformed trigger set is reported by validation, not here: this only decides whether to inject
	authenticationEnabled, err := functionconfig.AuthenticationEnabledForTriggers(function.Spec.Triggers)
	if err != nil {
		return false
	}

	return authenticationEnabled
}

// processorAuthProxyRoute is the auth-proxy's route for the processor: it listens on a port of its own and
// forwards to the processor's HTTP port on the pod-local loopback
func (lc *lazyClient) processorAuthProxyRoute() authproxy.Route {
	return authproxy.LoopbackRoute(abstract.AuthProxyProcessorListenPort, abstract.FunctionContainerHTTPPort)
}

// authProxySidecarPortMapping maps each user sidecar container port to the auth-proxy listen port that fronts
// it. A user sidecar keeps binding its own port, so the proxy cannot reuse it - each port gets one from the
// reserved band instead, assigned in spec order.
func (lc *lazyClient) authProxySidecarPortMapping(function *nuclioio.NuclioFunction) (map[int32]int32, error) {
	portMapping := map[int32]int32{}
	nextListenPort := int32(abstract.AuthProxySidecarListenPortRangeStart)

	for _, sidecar := range function.Spec.Sidecars {
		for _, port := range sidecar.Ports {
			if port.ContainerPort >= abstract.AuthProxySidecarListenPortRangeStart &&
				port.ContainerPort <= abstract.AuthProxySidecarListenPortRangeEnd {
				return nil, errors.Errorf("Sidecar port is reserved for the auth-proxy; port: %d", port.ContainerPort)
			}

			if nextListenPort > abstract.AuthProxySidecarListenPortRangeEnd {
				return nil, errors.Errorf("Too many sidecar ports to front; maximum is %d",
					abstract.AuthProxySidecarListenPortRangeEnd-abstract.AuthProxySidecarListenPortRangeStart+1)
			}

			portMapping[port.ContainerPort] = nextListenPort
			nextListenPort++
		}
	}

	return portMapping, nil
}

// authProxyRoutes returns the auth-proxy's listeners for the function. The first is always the processor's
// route; the rest front user sidecar ports. The sidecars are walked in spec order rather than over the port
// mapping, since map iteration order is randomized and would churn the sidecar's --routes argument - and with
// it the deployment spec - on every reconcile.
func (lc *lazyClient) authProxyRoutes(function *nuclioio.NuclioFunction) ([]authproxy.Route, error) {
	portMapping, err := lc.authProxySidecarPortMapping(function)
	if err != nil {
		return nil, err
	}

	// one route per mapped sidecar port, plus the processor's; sidecar port numbers are unique across
	// containers (see kube.Platform.validateContainerPorts), so the mapping holds one entry per declared port
	routes := make([]authproxy.Route, len(portMapping)+1)
	routes[0] = lc.processorAuthProxyRoute()

	routeIndex := 1
	for _, sidecar := range function.Spec.Sidecars {
		for _, port := range sidecar.Ports {
			routes[routeIndex] = authproxy.LoopbackRoute(int(portMapping[port.ContainerPort]), int(port.ContainerPort))
			routeIndex++
		}
	}
	return routes, nil
}

// injectAuthProxySidecar appends the platform's auth-proxy sidecar to the pod: it terminates
// authentication for the function's traffic (the Kubernetes Service is repointed to it, see
// populateServiceSpec) and forwards allowed requests over the pod-local loopback to the processor and to
// any user sidecar port.
func (lc *lazyClient) injectAuthProxySidecar(ctx context.Context,
	function *nuclioio.NuclioFunction,
	deploymentSpec *appsv1.DeploymentSpec,
	volumeMounts []v1.VolumeMount) error {

	platformConfig := lc.platformConfigurationProvider.GetPlatformConfiguration()

	// functionAuthenticationEnabled already found a valid HTTP trigger + authentication mode
	authMode, err := functionconfig.GetHTTPTriggerMode(function.Spec.Triggers)
	if err != nil {
		return errors.Wrap(err, "Failed to get http trigger mode for function")
	}

	// the proxy must front every port the Service publishes, so a port it cannot front fails the whole
	// injection - a partially fronted function would expose an unauthenticated port
	routes, err := lc.authProxyRoutes(function)
	if err != nil {
		return errors.Wrap(err, "Failed to resolve auth-proxy sidecar routes")
	}

	containerPorts := make([]v1.ContainerPort, 0, len(routes))
	for _, route := range routes {
		containerPorts = append(containerPorts, v1.ContainerPort{
			Name:          abstract.AuthProxySidecarPortName(route.ListenPort),
			ContainerPort: int32(route.ListenPort),
			Protocol:      v1.ProtocolTCP,
		})
	}

	args := []string{
		"auth-proxy",
		fmt.Sprintf("--mode=%s", auth.ProxyModeReverseProxy),
		fmt.Sprintf("--routes=%s", authproxy.FormatRoutes(routes)),
		fmt.Sprintf("--auth-mode=%s", authMode),
	}

	switch auth.AuthenticationMode(authMode) {
	case auth.AuthenticationModeAPI, auth.AuthenticationModeBrowser:
		// only api and browser modes delegate to the auth-url
		if platformConfig.Authentication.AuthURL != "" {
			args = append(args, fmt.Sprintf("--auth-url=%s", platformConfig.Authentication.AuthURL))
		}
		if platformConfig.Authentication.SignInURL != "" {
			args = append(args, fmt.Sprintf("--signin-url=%s", platformConfig.Authentication.SignInURL))
		}
		if platformConfig.Authentication.AuthKind != "" {
			args = append(args, fmt.Sprintf("--auth-kind=%s", platformConfig.Authentication.AuthKind))
		}
	case auth.AuthenticationModeExternal:
		// external auth mode requires the issuer to be mounted
		issuerVolume, issuerVolumeMount, err := lc.resolveIssuerVolume(function)
		if err != nil {
			return errors.Wrap(err, "Failed to resolve issuer volume")
		}
		deploymentSpec.Template.Spec.Volumes = append(deploymentSpec.Template.Spec.Volumes, issuerVolume)
		volumeMounts = append(volumeMounts, issuerVolumeMount)
		args = append(args, fmt.Sprintf("--issuer-config=%s", auth.DefaultIssuerConfigPath))
	}

	container := v1.Container{
		Name:         abstract.AuthProxySidecarContainerName,
		Image:        platformConfig.Authentication.AuthSidecarImage,
		Args:         args,
		VolumeMounts: volumeMounts,
		Ports:        containerPorts,
	}

	// basicAuth credentials are scrubbed onto the function's own secret; the sidecar restores them itself
	// from the mounted processor config + secret (see cmd/authproxy/app/authproxy.go:readBasicAuthCredentials),
	// mirroring how the processor restores its own configuration.
	if auth.AuthenticationMode(authMode) == auth.AuthenticationModeBasicAuth {
		container.Env = append(container.Env, v1.EnvVar{
			Name:  common.RestoreConfigFromSecretEnvVar,
			Value: "true",
		})
	}

	lc.platformConfigurationProvider.GetPlatformConfiguration().EnrichSupplementaryContainerResources(ctx,
		lc.logger,
		&container.Resources)

	deploymentSpec.Template.Spec.Containers = append(deploymentSpec.Template.Spec.Containers, container)
	return nil
}

// resolveIssuerVolume builds the volume and mount that expose the function's issuer, a key of the project's
// issuer ConfigMap, to the auth-proxy as issuer.json. It is a directory mount (not subPath) so that an
// issuer edit reaches the running sidecar.
func (lc *lazyClient) resolveIssuerVolume(function *nuclioio.NuclioFunction) (v1.Volume, v1.VolumeMount, error) {
	projectName, ok := function.Labels[common.NuclioResourceLabelKeyProjectName]
	if !ok || projectName == "" {
		return v1.Volume{}, v1.VolumeMount{}, errors.New("Function does not have a project label, cannot mount its authentication issuer")
	}

	httpTrigger, err := functionconfig.GetHTTPTrigger(function.Spec.Triggers)
	if err != nil {
		return v1.Volume{}, v1.VolumeMount{}, errors.Wrap(err, "Failed to get HTTP trigger for issuer volume")
	}
	authConfig, err := auth.FunctionAuthConfigFromAttributes(httpTrigger.Attributes, auth.AuthenticationModeExternal)
	if err != nil {
		return v1.Volume{}, v1.VolumeMount{}, errors.Wrap(err, "Failed to decode external authentication config")
	}

	configMapName := auth.IssuerConfigMapName(
		lc.platformConfigurationProvider.GetPlatformConfiguration().Authentication.GetIssuerConfigMapPrefix(),
		projectName)

	volume := v1.Volume{
		Name: issuerVolumeName,
		VolumeSource: v1.VolumeSource{
			ConfigMap: &v1.ConfigMapVolumeSource{
				LocalObjectReference: v1.LocalObjectReference{Name: configMapName},
				Items: []v1.KeyToPath{
					{Key: authConfig.ExternalIssuer, Path: path.Base(auth.DefaultIssuerConfigPath)},
				},
			},
		},
	}
	volumeMount := v1.VolumeMount{
		Name:      issuerVolumeName,
		MountPath: path.Dir(auth.DefaultIssuerConfigPath),
		ReadOnly:  true,
	}
	return volume, volumeMount, nil
}

func (lc *lazyClient) resolveDeploymentStrategy(function *nuclioio.NuclioFunction) appsv1.DeploymentStrategyType {

	// Since k8s (ATM) does not support rolling update for GPU
	// redeploying a Nuclio function will get stuck if no GPU is available
	// to overcome it, we simply change the update strategy to recreate
	// so k8s will kill the existing pod\function and create the new one
	if function.Spec.PositiveGPUResourceLimit() {

		// requested a gpu resource, change to recreate
		return appsv1.RecreateDeploymentStrategyType
	}
	// no gpu resources requested, set to rollingUpdate (default)
	return appsv1.RollingUpdateDeploymentStrategyType
}

func (lc *lazyClient) enrichDeploymentFromPlatformConfiguration(function *nuclioio.NuclioFunction,
	deployment *appsv1.Deployment,
	method deploymentResourceMethod) error {

	var allowResolvingDeploymentStrategy = true

	// explicit deployment strategy given on function spec
	if function.Spec.DeploymentStrategy != nil {
		allowResolvingDeploymentStrategy = false
		deployment.Spec.Strategy = *function.Spec.DeploymentStrategy
	}

	// get deployment augmented configurations
	deploymentAugmentedConfigs, err := lc.getDeploymentAugmentedConfigs(function)
	if err != nil {
		return errors.Wrap(err, "Failed to get deployment augmented configs")
	}

	// merge
	for _, augmentedConfig := range deploymentAugmentedConfigs {
		if augmentedConfig.Kubernetes.Deployment != nil {
			if augmentedConfig.Kubernetes.Deployment.Spec.Strategy.Type != "" ||
				augmentedConfig.Kubernetes.Deployment.Spec.Strategy.RollingUpdate != nil {
				allowResolvingDeploymentStrategy = false
			}
			if err := mergo.Merge(&deployment.Spec, &augmentedConfig.Kubernetes.Deployment.Spec); err != nil {
				return errors.Wrap(err, "Failed to merge deployment spec")
			}
		}
	}

	switch method {

	// on create, change inplace the deployment strategy
	case createDeploymentResourceMethod:
		if allowResolvingDeploymentStrategy {
			deployment.Spec.Strategy.Type = lc.resolveDeploymentStrategy(function)
		}
	case updateDeploymentResourceMethod:
		if allowResolvingDeploymentStrategy {
			newDeploymentStrategyType := lc.resolveDeploymentStrategy(function)
			if newDeploymentStrategyType != deployment.Spec.Strategy.Type {

				// if current strategy is rolling update, in order to change it to `Recreate`
				// we must remove `rollingUpdate` field
				if deployment.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType &&
					newDeploymentStrategyType == appsv1.RecreateDeploymentStrategyType {
					deployment.Spec.Strategy.RollingUpdate = nil
				}
				deployment.Spec.Strategy.Type = newDeploymentStrategyType
			}
		}
	}
	return nil
}

func (lc *lazyClient) getDeploymentAugmentedConfigs(function *nuclioio.NuclioFunction) (
	[]platformconfig.LabelSelectorAndConfig, error) {

	// NOTE: supports spec only for now. in the future we can remove .Spec and try to merge both meta and spec
	return lc.getMatchingFunctionAugmentedConfigs(lc.getFunctionLabels(function))
}

// getMatchingFunctionAugmentedConfigs returns the platform's function augmented configs whose label selector
// matches the given function labels
func (lc *lazyClient) getMatchingFunctionAugmentedConfigs(functionLabels labels.Set) (
	[]platformconfig.LabelSelectorAndConfig, error) {
	var configs []platformconfig.LabelSelectorAndConfig

	platformConfig := lc.platformConfigurationProvider.GetPlatformConfiguration()

	for _, augmentedConfig := range platformConfig.FunctionAugmentedConfigs {

		selector, err := metav1.LabelSelectorAsSelector(&augmentedConfig.LabelSelector)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to get selector from label selector")
		}

		if selector.Matches(functionLabels) {
			configs = append(configs, augmentedConfig)
		}
	}

	return configs, nil
}

// copyFunction returns a copy of the given function that shares no state with it.
// nuclioio.NuclioFunction.DeepCopy() alone doesn't cut it - functionconfig.Spec.DeepCopyInto() is a shallow
// copy (see the TODO there), leaving the spec's slices, maps and pointers shared with the original. the spec is
// therefore copied by round tripping it through JSON, which is how it is read from the function CRD to begin with
func copyFunction(function *nuclioio.NuclioFunction) (*nuclioio.NuclioFunction, error) {
	functionCopy := function.DeepCopy()

	encodedFunctionSpec, err := json.Marshal(&function.Spec)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to marshal function spec")
	}

	functionCopy.Spec = functionconfig.Spec{}
	if err := json.Unmarshal(encodedFunctionSpec, &functionCopy.Spec); err != nil {
		return nil, errors.Wrap(err, "Failed to unmarshal function spec")
	}

	return functionCopy, nil
}

func (lc *lazyClient) createOrUpdateHorizontalPodAutoscaler(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (*autosv2.HorizontalPodAutoscaler, error) {

	minReplicas := function.GetComputedMinReplicas()
	maxReplicas := function.GetComputedMaxReplicas()
	lc.logger.DebugWithCtx(ctx,
		"Create/Update hpa",
		"functionName", function.Name,
		"minReplicas", minReplicas,
		"maxReplicas", maxReplicas)

	// hpa min replicas must be equal or greater than 1
	if minReplicas < 1 {
		minReplicas = int32(1)
	}

	// hpa max replicas must be equal or greater than 1
	if maxReplicas < 1 {
		maxReplicas = int32(1)
	}

	getHorizontalPodAutoscaler := func() (interface{}, error) {
		return lc.kubeClientSet.GetHorizontalPodAutoscaler(
			ctx,
			function.Namespace,
			kube.HPANameFromFunctionName(function.Name))
	}

	horizontalPodAutoscalerIsDeleting := func(resource interface{}) bool {
		return (resource).(*autosv2.HorizontalPodAutoscaler).DeletionTimestamp != nil
	}

	createHorizontalPodAutoscaler := func() (interface{}, error) {
		if minReplicas == maxReplicas {
			return nil, nil
		}

		metricSpecs, err := lc.GetFunctionMetricSpecs(function)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to get function metric specs")
		}

		hpa := autosv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kube.HPANameFromFunctionName(function.Name),
				Namespace: function.Namespace,
				Labels:    functionLabels,
			},
			Spec: autosv2.HorizontalPodAutoscalerSpec{
				MinReplicas: &minReplicas,
				MaxReplicas: maxReplicas,
				Metrics:     metricSpecs,
				ScaleTargetRef: autosv2.CrossVersionObjectReference{
					APIVersion: "apps/v1",
					Kind:       "Deployment",
					Name:       kube.DeploymentNameFromFunctionName(function.Name),
				},
			},
		}

		return lc.kubeClientSet.CreateHorizontalPodAutoscaler(ctx, function.Namespace, &hpa)
	}

	updateHorizontalPodAutoscaler := func(resourceToUpdate interface{}) (interface{}, error) {
		hpa := resourceToUpdate.(*autosv2.HorizontalPodAutoscaler)

		metricSpecs, err := lc.GetFunctionMetricSpecs(function)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to get function metric specs")
		}

		hpa.Spec.Metrics = metricSpecs
		hpa.Labels = functionLabels
		hpa.Spec.MinReplicas = &minReplicas
		hpa.Spec.MaxReplicas = maxReplicas

		// when the min replicas equal the max replicas, there's no need for hpa resourceToUpdate
		if minReplicas == maxReplicas {
			propogationPolicy := metav1.DeletePropagationForeground
			deleteOptions := &metav1.DeleteOptions{
				PropagationPolicy: &propogationPolicy,
			}

			lc.logger.DebugWithCtx(ctx,
				"Deleting hpa - min replicas and max replicas are equal",
				"functionName", function.Name,
				"name", hpa.Name)

			return nil, lc.kubeClientSet.DeleteHorizontalPodAutoscaler(ctx, function.Namespace, hpa.Name, *deleteOptions)
		}

		return lc.kubeClientSet.UpdateHorizontalPodAutoscaler(ctx, function.Namespace, hpa)
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"hpa",
		getHorizontalPodAutoscaler,
		horizontalPodAutoscalerIsDeleting,
		createHorizontalPodAutoscaler,
		updateHorizontalPodAutoscaler)

	// a resource can be nil if it didn't meet preconditions and wasn't created
	if err != nil || resource == nil {
		return nil, err
	}

	return resource.(*autosv2.HorizontalPodAutoscaler), err
}

func (lc *lazyClient) createOrUpdateIngress(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (*networkingv1.Ingress, error) {

	getIngress := func() (interface{}, error) {
		return lc.kubeClientSet.GetIngress(ctx, function.Namespace, kube.IngressNameFromFunctionName(function.Name))
	}

	ingressIsDeleting := func(resource interface{}) bool {
		return (resource).(*networkingv1.Ingress).DeletionTimestamp != nil
	}

	createIngress := func() (interface{}, error) {
		ingressMeta := metav1.ObjectMeta{
			Name:      kube.IngressNameFromFunctionName(function.Name),
			Namespace: function.Namespace,
			Labels:    functionLabels,
		}

		ingressSpec := networkingv1.IngressSpec{}

		if err := lc.populateIngressConfig(ctx, functionLabels, function, &ingressMeta, &ingressSpec); err != nil {
			return nil, errors.Wrap(err, "Failed to populate ingress spec")
		}

		// if there are no rules, don't create an ingress
		if len(ingressSpec.Rules) == 0 {
			return nil, nil
		}

		return lc.kubeClientSet.CreateIngress(ctx, function.Namespace, &networkingv1.Ingress{
			ObjectMeta: ingressMeta,
			Spec:       ingressSpec,
		})
	}

	updateIngress := func(resource interface{}) (interface{}, error) {
		ingress := resource.(*networkingv1.Ingress)

		// save to bool if there are current rules
		ingressRulesExist := len(ingress.Spec.Rules) > 0

		// older controller version: clear all managed fields
		if common.IsNuclioVersionStale(ingress.Annotations[common.NuclioAnnotationKeyVersion]) {
			ingress.Labels = functionLabels
			ingress.Spec = networkingv1.IngressSpec{}
		}

		if err := lc.populateIngressConfig(ctx, functionLabels, function, &ingress.ObjectMeta, &ingress.Spec); err != nil {
			return nil, errors.Wrap(err, "Failed to populate ingress spec")
		}

		if len(ingress.Spec.Rules) == 0 {

			// if there are no rules and previously were, delete the ingress resource
			if ingressRulesExist {
				propagationPolicy := metav1.DeletePropagationForeground
				deleteOptions := &metav1.DeleteOptions{
					PropagationPolicy: &propagationPolicy,
				}

				err := lc.kubeClientSet.DeleteIngress(ctx, function.Namespace, kube.IngressNameFromFunctionName(function.Name), *deleteOptions)
				return nil, err

			}

			// there's nothing to update
			return nil, nil
		}

		return lc.kubeClientSet.UpdateIngress(ctx, function.Namespace, ingress)
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"ingress",
		getIngress,
		ingressIsDeleting,
		createIngress,
		updateIngress)

	if err != nil {
		return nil, err
	}

	if resource == nil {
		return nil, nil
	}

	return resource.(*networkingv1.Ingress), err
}

func (lc *lazyClient) deleteCronJobs(ctx context.Context, functionName, functionNamespace string) error {
	lc.logger.InfoWithCtx(ctx, "Deleting function cron jobs", "functionName", functionName)

	functionNameLabel := fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName)

	zero := int64(0)
	deleteInBackground := metav1.DeletePropagationBackground
	return lc.kubeClientSet.DeleteCollectionCronJobs(ctx,
		functionNamespace,
		metav1.DeleteOptions{
			GracePeriodSeconds: &zero,
			PropagationPolicy:  &deleteInBackground,
		},
		metav1.ListOptions{LabelSelector: functionNameLabel})
}

func (lc *lazyClient) createOrUpdateCronJob(ctx context.Context,
	functionLabels labels.Set,
	extraMetaLabels labels.Set,
	function *nuclioio.NuclioFunction,
	jobName string,
	cronJobSpec *batchv1.CronJobSpec,
	suspendCronJob bool) (*batchv1.CronJob, error) {

	// should cron job be suspended or not (true when function is paused)
	cronJobSpec.Suspend = &suspendCronJob

	// prepare cron job meta labels
	cronJobMetaLabels := labels.Merge(functionLabels, extraMetaLabels)

	getCronJob := func() (interface{}, error) {
		cronJobs, err := lc.kubeClientSet.ListCronJobs(ctx, function.Namespace,
			metav1.ListOptions{
				LabelSelector: cronJobMetaLabels.String(),
			})

		if err != nil {
			return nil, errors.Wrapf(err, "Failed getting cron jobs for function %s", function.Name)
		}
		if len(cronJobs.Items) == 0 {

			// purposefully return a k8s NotFound because the `createOrUpdateResource` checks the err type
			return nil, apierrors.NewNotFound(nuclioio.Resource("cronjob"), jobName)
		}
		return &cronJobs.Items[0], nil
	}

	cronJobIsDeleting := func(resource interface{}) bool {
		return (resource).(*batchv1.CronJob).DeletionTimestamp != nil
	}

	// Prepare the new cron job object

	cronJobMeta := metav1.ObjectMeta{
		Name:      kube.CronJobName(),
		Namespace: function.Namespace,
		Labels:    cronJobMetaLabels,
	}

	// prepare pod template labels
	podTemplateLabels := labels.Set{
		common.NuclioLabelKeyFunctionCronJobPod: "true",
	}
	podTemplateLabels = labels.Merge(podTemplateLabels, functionLabels)
	cronJobSpec.JobTemplate.Spec.Template.Labels = podTemplateLabels

	// this new object will be used both on creation/update
	newCronJob := batchv1.CronJob{
		ObjectMeta: cronJobMeta,
		Spec:       *cronJobSpec,
	}

	createCronJob := func() (interface{}, error) {
		return lc.kubeClientSet.CreateCronJob(ctx, function.Namespace, &newCronJob)
	}

	updateCronJob := func(resource interface{}) (interface{}, error) {
		cronJob := resource.(*batchv1.CronJob)

		// Use the original name of the CronJob
		newCronJob.Name = cronJob.Name

		// set the contents of the cron job pointer to be the updated cron job
		*cronJob = newCronJob

		resultCronJob, err := lc.kubeClientSet.UpdateCronJob(ctx, function.Namespace, cronJob)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to update cron job")
		}

		return resultCronJob, nil
	}

	resource, err := lc.createOrUpdateResource(ctx,
		"cronJob",
		getCronJob,
		cronJobIsDeleting,
		createCronJob,
		updateCronJob)

	if err != nil {
		return nil, err
	}

	if resource == nil {
		return nil, nil
	}

	return resource.(*batchv1.CronJob), err
}

func (lc *lazyClient) compileCronTriggerLabelSelector(functionName, additionalLabels string) string {
	labelSelector := labels.Set{
		common.NuclioLabelKeyComponent:            "cron-trigger",
		common.NuclioResourceLabelKeyFunctionName: functionName,
	}.String()

	if additionalLabels != "" {
		labelSelector += fmt.Sprintf(",%s", additionalLabels)
	}
	return labelSelector
}

func (lc *lazyClient) compileCronTriggerNotInSliceLabels(slice []string) (string, error) {
	if len(slice) == 0 {
		return "", nil
	}

	labelSet, err := labels.NewRequirement(common.NuclioLabelKeyFunctionCronTriggerName,
		selection.NotIn,
		slice)
	if err != nil {
		return "", errors.Wrap(err, "Failed to create cron trigger list requirement label")
	}
	return labelSet.String(), nil
}

func (lc *lazyClient) initClassLabels() {
	lc.classLabels[common.NuclioLabelKeyClass] = "function"
	lc.classLabels[common.NuclioLabelKeyApp] = "functionres"
}

func (lc *lazyClient) getFunctionLabels(function *nuclioio.NuclioFunction) labels.Set {
	result := labels.Set{}

	for labelKey, labelValue := range function.Labels {

		// CRD-only labels (migration labels and the trusted issuer label) are platform bookkeeping on the CRD.
		// They must not reach the rendered resources: this label set becomes the Service's selector and, on
		// create, the pod template's labels, but the update path rewrites the Service selector without
		// rewriting the pod labels - so a label added to an existing function would leave the Service
		// selecting no pods at all. The trusted issuer label is such a label: it only serves listing functions
		// by issuer, and it can be added, changed or removed when the function's authentication changes.
		if isCRDOnlyLabel(labelKey) {
			continue
		}
		result[labelKey] = labelValue
	}

	for labelKey, labelValue := range lc.classLabels {
		result[labelKey] = labelValue
	}

	return result
}

// isCRDOnlyLabel reports whether a function label is platform bookkeeping that stays on the CRD only
func isCRDOnlyLabel(labelKey string) bool {
	return strings.HasPrefix(labelKey, common.NuclioLabelKeyMigrationPrefix) ||
		labelKey == common.NuclioResourceLabelKeyTrustedIssuer
}

// addDefaultFunctionPodLabels adds the platform default pod labels to the deployment's pod template, except those whose
// key the pod template or the function labels already have, and records the added keys in a deployment annotation.
// The labels are replaced with a new set, so the defaults never reach the selector the pod template labels may alias
func (lc *lazyClient) addDefaultFunctionPodLabels(deployment *appsv1.Deployment, functionLabels labels.Set) {
	defaultPodLabels := lc.platformConfigurationProvider.GetPlatformConfiguration().Kube.DefaultFunctionPodLabels
	if len(defaultPodLabels) == 0 {
		return
	}

	podTemplateLabels := labels.Merge(deployment.Spec.Template.Labels, nil)
	var addedLabelKeys []string
	for labelKey, labelValue := range defaultPodLabels {
		if _, exists := podTemplateLabels[labelKey]; exists {
			continue
		}
		if _, setOnFunction := functionLabels[labelKey]; setOnFunction {
			continue
		}
		podTemplateLabels[labelKey] = labelValue
		addedLabelKeys = append(addedLabelKeys, labelKey)
	}
	deployment.Spec.Template.Labels = podTemplateLabels

	if len(addedLabelKeys) == 0 {
		return
	}

	// record which labels came from the defaults. The pod template alone can't tell them apart from the selector,
	// function, augmented config or externally added labels, and a default removed from the platform configuration
	// can't be derived from it anymore. Without this record, a later reconciliation couldn't remove or change a
	// default on an existing function without risking the labels it doesn't own. kubectl apply keeps its
	// last-applied-configuration annotation for the same reason
	sort.Strings(addedLabelKeys)
	if deployment.Annotations == nil {
		deployment.Annotations = map[string]string{}
	}
	deployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels] = strings.Join(addedLabelKeys, ",")
}

// removeDefaultFunctionPodLabels removes the platform default pod labels a previous reconciliation added to the
// deployment's pod template, so addDefaultFunctionPodLabels applies the current defaults. Labels the deployment
// selector has are kept, as the pod template must keep matching the immutable selector
func (lc *lazyClient) removeDefaultFunctionPodLabels(deployment *appsv1.Deployment) {
	addedLabelKeys := deployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels]
	if addedLabelKeys == "" {
		return
	}

	var selectorLabels map[string]string
	if deployment.Spec.Selector != nil {
		selectorLabels = deployment.Spec.Selector.MatchLabels
	}
	podTemplateLabels := labels.Merge(deployment.Spec.Template.Labels, nil)
	for _, labelKey := range strings.Split(addedLabelKeys, ",") {
		if _, inSelector := selectorLabels[labelKey]; inSelector {
			continue
		}
		delete(podTemplateLabels, labelKey)
	}
	deployment.Spec.Template.Labels = podTemplateLabels
}

// getDeploymentLabels returns the labels of the function Deployment object itself: the function labels plus
// the component label, overriding any user value. It returns a copy because functionLabels is also the
// Deployment selector and the pod labels, and a selector cannot change on an existing Deployment.
func (lc *lazyClient) getDeploymentLabels(functionLabels labels.Set) labels.Set {
	return labels.Merge(functionLabels, labels.Set{
		common.KubernetesLabelKeyComponent: common.NuclioLabelValueFunctionComponent,
	})
}

func (lc *lazyClient) getPodAnnotations(function *nuclioio.NuclioFunction) (map[string]string, error) {
	annotations := map[string]string{
		"nuclio.io/last-deploy-timestamp": function.Spec.LastDeployTimestamp,
	}

	// add annotations for prometheus pull
	if lc.functionsHaveMetricSink(lc.platformConfigurationProvider.GetPlatformConfiguration(), "prometheusPull") {
		annotations["nuclio.io/prometheus_pull"] = "true"
		annotations["nuclio.io/prometheus_pull_port"] = strconv.Itoa(abstract.FunctionContainerMetricPort)
	}

	// add function annotations
	for annotationKey, annotationValue := range function.Annotations {
		annotations[annotationKey] = annotationValue
	}

	// set default container annotation if not exists, for logging purposes
	defaultContainerAnnotation := common.AnnotationKubectlDefaultContainer
	if _, ok := annotations[defaultContainerAnnotation]; !ok {
		annotations[defaultContainerAnnotation] = common.FunctionContainerName
	}

	return annotations, nil
}

func (lc *lazyClient) getDeploymentAnnotations(function *nuclioio.NuclioFunction) (map[string]string, error) {
	annotations := make(map[string]string)

	if function.Spec.Description != "" {
		annotations["description"] = function.Spec.Description
	}

	serializedFunctionConfigJSON, err := lc.serializeFunctionJSON(function)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get function as JSON")
	}

	annotations["nuclio.io/function-config"] = serializedFunctionConfigJSON
	annotations[common.NuclioAnnotationKeyVersion] = common.GetNuclioVersion()

	// add function annotations
	for annotationKey, annotationValue := range function.Annotations {
		annotations[annotationKey] = annotationValue
	}

	annotations[common.NuclioAnnotationKeyReadinessTimeoutSeconds] = strconv.Itoa(
		lc.platformConfigurationProvider.GetPlatformConfiguration().
			GetFunctionReadinessTimeoutOrDefault(function.Spec.ReadinessTimeoutSeconds))

	return annotations, nil
}

func (lc *lazyClient) getFunctionEnvironment(functionLabels labels.Set,
	function *nuclioio.NuclioFunction) []v1.EnvVar {
	env := function.Spec.Env

	env = append(env, v1.EnvVar{Name: "NUCLIO_FUNCTION_NAME", Value: functionLabels[common.NuclioResourceLabelKeyFunctionName]})
	env = append(env, v1.EnvVar{Name: "NUCLIO_FUNCTION_VERSION", Value: functionLabels[common.NuclioLabelKeyFunctionVersion]})
	env = append(env, v1.EnvVar{
		Name: "NUCLIO_FUNCTION_INSTANCE",
		ValueFrom: &v1.EnvVarSource{
			FieldRef: &v1.ObjectFieldSelector{
				FieldPath: "metadata.name",
			},
		},
	})

	// remove internal env vars from the function spec env
	for _, internalEnvVar := range []v1.EnvVar{
		{
			Name:  common.RestoreConfigFromSecretEnvVar,
			Value: "true",
		},
	} {
		function.Spec.Env = common.RemoveEnvFromSlice(internalEnvVar, function.Spec.Env)
	}

	return env
}

func (lc *lazyClient) serializeFunctionJSON(function *nuclioio.NuclioFunction) (string, error) {
	body, err := json.Marshal(function.Spec)
	if err != nil {
		return "", errors.Wrap(err, "Failed to marshal JSON")
	}

	var pbody bytes.Buffer
	err = json.Compact(&pbody, body)
	if err != nil {
		return "", errors.Wrap(err, "Failed to compact JSON")
	}

	return pbody.String(), nil
}

func (lc *lazyClient) populateServiceSpec(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	spec *v1.ServiceSpec) error {

	if function.Status.State == functionconfig.FunctionStateScaledToZero ||
		function.Status.State == functionconfig.FunctionStateWaitingForScaleResourcesToZero ||
		// when scaling from zero we patch the service selector only after all other resources are ready
		function.Status.State == functionconfig.FunctionStateWaitingForScaleResourcesFromZero {

		// pass all further requests to DLX service
		spec.Selector = map[string]string{common.NuclioLabelKeyApp: "dlx"}
	} else {
		spec.Selector = functionLabels
	}

	spec.Type = functionconfig.ResolveFunctionServiceType(
		&function.Spec,
		lc.platformConfigurationProvider.GetPlatformConfiguration().Kube.DefaultServiceType)
	serviceTypeIsNodePort := spec.Type == v1.ServiceTypeNodePort
	functionHTTPPort := function.Spec.GetHTTPPort()

	// update the service's node port on the following conditions:
	// 1. this is a new service (spec.Ports is an empty list)
	// 2. this is an existing service (spec.Ports is not an empty list) BUT not if the service already has a node port
	//    and the function specifies 0 (meaning auto assign). This is to prevent cases where service already has a node
	//    port and then updating it causes node port change
	// 3. this is an existing service (spec.Ports is not an empty list) and node port was previously configured, but
	//    the trigger type has been updated to ClusterIP(or any other type which isn't NodePort).
	if len(spec.Ports) == 0 ||
		(spec.Ports[0].NodePort == 0 || function.Spec.GetHTTPPort() != 0) ||
		(spec.Ports[0].NodePort != 0 && !serviceTypeIsNodePort) {

		spec.Ports = []v1.ServicePort{
			{
				Name: abstract.FunctionContainerHTTPPortName,
				Port: int32(abstract.FunctionContainerHTTPPort),
			},
		}
		if serviceTypeIsNodePort {
			spec.Ports[0].NodePort = int32(functionHTTPPort)
		} else {
			spec.Ports[0].NodePort = 0
		}
		lc.logger.DebugWithCtx(ctx,
			"Updating service node port",
			"functionName", function.Name,
			"ports", spec.Ports)
	}

	// With function-level authentication enabled, the Service target port is
	// redirected to the auth-proxy to prevent authentication bypass. Offline states
	// are excluded because DLX authenticates requests on the function's HTTP port.
	authProxyFronting := lc.functionAuthenticationEnabled(function) &&
		function.Status.State != functionconfig.FunctionStateScaledToZero &&
		function.Status.State != functionconfig.FunctionStateWaitingForScaleResourcesToZero &&
		function.Status.State != functionconfig.FunctionStateWaitingForScaleResourcesFromZero

	// the block above rebuilds the http port only on some passes, so its target is set here on every pass -
	// otherwise it would not follow the function in and out of the states the DLX serves
	httpTargetPort := int32(abstract.FunctionContainerHTTPPort)
	if authProxyFronting {
		httpTargetPort = int32(abstract.AuthProxyProcessorListenPort)
	}
	for portIndex, port := range spec.Ports {
		if port.Name == abstract.FunctionContainerHTTPPortName {
			spec.Ports[portIndex].TargetPort = intstr.FromInt32(httpTargetPort)
		}
	}

	// add additional ports for sidecars
	if function.Spec.Sidecars != nil {
		sidecarPortMapping := map[int32]int32{}

		// with the feature off, sidecarPortMapping stays empty and every port targets the sidecar as before
		if authProxyFronting {
			resolvedPortMapping, err := lc.authProxySidecarPortMapping(function)
			if err != nil {
				return errors.Wrap(err, "Failed to resolve auth-proxy sidecar ports")
			}
			sidecarPortMapping = resolvedPortMapping
		}

		if len(spec.Ports) == 0 {
			spec.Ports = []v1.ServicePort{}
		}
		for _, sidecar := range function.Spec.Sidecars {
			for _, port := range sidecar.Ports {
				targetPort := port.ContainerPort
				if proxyListenPort, found := sidecarPortMapping[port.ContainerPort]; found {
					targetPort = proxyListenPort
				}
				spec.Ports = lc.addOrUpdatePort(spec.Ports, v1.ServicePort{
					Name:       port.Name,
					Port:       port.ContainerPort,
					TargetPort: intstr.FromInt32(targetPort),
				})
			}
		}
	}

	// check if platform requires additional ports
	platformServicePorts := lc.getServicePortsFromPlatform(lc.platformConfigurationProvider.GetPlatformConfiguration())

	// make sure the ports exist (add if not)
	spec.Ports = lc.ensureServicePortsExist(spec.Ports, platformServicePorts)

	return nil
}

func (lc *lazyClient) addOrUpdatePort(ports []v1.ServicePort, port v1.ServicePort) []v1.ServicePort {
	for i, existingPort := range ports {
		if existingPort.Name == port.Name {
			ports[i] = port
			return ports
		}

		if existingPort.Port == port.Port {
			ports[i] = port
			return ports
		}
	}

	return append(ports, port)
}

func (lc *lazyClient) getServicePortsFromPlatform(platformConfiguration *platformconfig.Config) []v1.ServicePort {
	var servicePorts []v1.ServicePort

	if lc.functionsHaveMetricSink(platformConfiguration, "prometheusPull") {
		servicePorts = append(servicePorts, v1.ServicePort{
			Name: abstract.FunctionContainerMetricPortName,
			Port: int32(abstract.FunctionContainerMetricPort),
		})
	}

	return servicePorts
}

func (lc *lazyClient) functionsHaveMetricSink(platformConfiguration *platformconfig.Config, kind string) bool {
	metricSinks, err := platformConfiguration.GetFunctionMetricSinks()
	if err != nil {
		return false
	}

	for _, metricSink := range metricSinks {
		if metricSink.Kind == kind {
			return true
		}
	}

	return false
}

func (lc *lazyClient) functionsHaveAutoScaleMetrics(platformConfiguration *platformconfig.Config) bool {
	autoScaleMetrics := platformConfiguration.AutoScale
	if autoScaleMetrics.MetricName == "" || autoScaleMetrics.TargetValue == "" {
		return false
	}

	return true
}

func (lc *lazyClient) ensureServicePortsExist(to []v1.ServicePort, from []v1.ServicePort) []v1.ServicePort {

	// iterate over from and check that it's in to
	for _, fromServicePort := range from {
		found := false

		for _, toServicePort := range to {
			if toServicePort.Name == fromServicePort.Name {
				found = true
				break
			}
		}

		if !found {
			to = append(to, fromServicePort)
		}
	}

	return to
}

func (lc *lazyClient) getCronTriggerInvocationURL(resources Resources, namespace string) (string, error) {
	functionService, err := resources.Service()
	if err != nil {
		return "", errors.Wrap(err, "Failed to get function service")
	}
	host, port := nuclio.GetDomainNameInvokeURL(functionService.Name, namespace)

	return fmt.Sprintf("%s:%d", host, port), nil
}

func (lc *lazyClient) generateCronTriggerCronJobSpec(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	resources Resources,
	cronTrigger functionconfig.Trigger) (*batchv1.CronJobSpec, error) {
	var err error
	one := int32(1)
	spec := batchv1.CronJobSpec{}

	type cronAttributes struct {
		Schedule          string
		Interval          string
		ConcurrencyPolicy string
		JobBackoffLimit   int32
		ServiceAccount    string
		Event             cron.Event
	}

	// get the attributes from the cron trigger
	var attributes cronAttributes
	if err = mapstructure.Decode(cronTrigger.Attributes, &attributes); err != nil {
		return nil, errors.Wrap(err, "Failed to decode cron trigger attributes")
	}

	// populate schedule
	if attributes.Interval != "" {
		spec.Schedule = fmt.Sprintf("@every %s", attributes.Interval)
	} else {
		spec.Schedule, err = lc.normalizeCronTriggerScheduleInput(attributes.Schedule)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to normalize cron schedule")
		}
	}

	functionAddress, err := lc.getCronTriggerInvocationURL(resources, function.Namespace)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get cron trigger invocation URL")
	}

	// Build curl args using exec form so the CronJob container invokes curl directly,
	// without a shell. This prevents user-supplied header keys/values or event body
	// from being interpreted as shell syntax (see GHSA-v5px-423j-pf7p).
	curlArgs := []string{"--silent"}

	// Pod-spec enrichment: only non-zero when the function has an authenticated HTTP trigger
	// alongside this cron trigger. Zero values leave the pod spec unchanged from today's behaviour.
	cronJobServiceAccountName, cronJobAutomountServiceAccountToken, cronJobEnv, authCurlArgs, err :=
		lc.buildCronJobAuthComponents(ctx, function, attributes.ServiceAccount)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to build cron job authentication components")
	}
	if attributes.ServiceAccount != "" && cronJobServiceAccountName == "" {
		lc.logger.DebugWithCtx(ctx,
			"Cron trigger service account is redundant, the cron job does not authenticate with a service account token",
			"functionName", function.Name,
			"serviceAccount", attributes.ServiceAccount)
	}
	curlArgs = append(curlArgs, authCurlArgs...)

	// user-supplied headers, sorted for deterministic ordering across reconciles
	userHeaderKeys := make([]string, 0, len(attributes.Event.Headers))
	for headerKey := range attributes.Event.Headers {
		userHeaderKeys = append(userHeaderKeys, headerKey)
	}
	sort.Strings(userHeaderKeys)
	for _, headerKey := range userHeaderKeys {
		curlArgs = append(curlArgs,
			"--header", fmt.Sprintf("%s: %s", headerKey, attributes.Event.GetHeaderString(headerKey)))
	}

	// default headers
	curlArgs = append(curlArgs,
		"--header", fmt.Sprintf("%s: %s", headers.InvokeTrigger, "cron"),
		"--header", fmt.Sprintf("%s: %s", headers.TargetName, function.Name),
	)

	// event body, compacted as JSON when valid (for size/readability, not for safety)
	if attributes.Event.Body != "" {
		eventBody := attributes.Event.Body
		eventBodyAsCompactedJSON := bytes.NewBuffer([]byte{})
		if err := json.Compact(eventBodyAsCompactedJSON, []byte(eventBody)); err == nil {
			eventBody = eventBodyAsCompactedJSON.String()
		}
		// use --data-raw, not --data: --data treats a leading '@' as "load file"
		// (and '@-' as "read stdin"), which would let a function spec author exfiltrate
		// a file from the CronJob pod via a body of e.g. "@/etc/passwd".
		curlArgs = append(curlArgs, "--data-raw", eventBody)
	}

	// retry settings and target URL (kept last so curl sees them after all flags)
	curlArgs = append(curlArgs,
		"--retry", "10",
		"--retry-delay", "1",
		"--retry-max-time", "10",
		"--retry-connrefused",
		functionAddress,
	)

	// get cron job retries until failing a job (default=2)
	jobBackoffLimit := attributes.JobBackoffLimit
	if jobBackoffLimit == 0 {
		jobBackoffLimit = 2
	}

	spec.JobTemplate = batchv1.JobTemplateSpec{
		Spec: batchv1.JobSpec{
			BackoffLimit: &jobBackoffLimit,
			Template: v1.PodTemplateSpec{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name: "function-invocator",
							Image: common.GetEnvOrDefaultString(
								"NUCLIO_CONTROLLER_CRON_TRIGGER_CRON_JOB_IMAGE_NAME",
								"curlimages/curl:8.22.0"),
							Command:         []string{"curl"},
							Args:            curlArgs,
							Env:             cronJobEnv,
							ImagePullPolicy: v1.PullPolicy(common.GetEnvOrDefaultString("NUCLIO_CONTROLLER_CRON_TRIGGER_CRON_JOB_IMAGE_PULL_POLICY", "IfNotPresent")),
						},
					},
					RestartPolicy:                v1.RestartPolicyNever,
					ServiceAccountName:           cronJobServiceAccountName,
					AutomountServiceAccountToken: cronJobAutomountServiceAccountToken,
					NodeSelector:                 function.Status.EnrichedNodeSelector,
					NodeName:                     function.Spec.NodeName,
					Affinity:                     function.Spec.Affinity,
					PriorityClassName:            function.Spec.PriorityClassName,
				},
			},
		},
	}

	lc.platformConfigurationProvider.GetPlatformConfiguration().EnrichFunctionContainerResources(ctx,
		lc.logger,
		&spec.JobTemplate.Spec.Template.Spec.Containers[0].Resources)

	// set concurrency policy if given (default to forbid - to protect the user from overdose of cron jobs)
	concurrencyPolicy := batchv1.ForbidConcurrent
	if attributes.ConcurrencyPolicy != "" {
		concurrencyPolicy = batchv1.ConcurrencyPolicy(cases.Title(language.Und).String(attributes.ConcurrencyPolicy))
	}
	spec.ConcurrencyPolicy = concurrencyPolicy

	// set default history limit (no need for more than one - makes kube jobs api clearer)
	spec.SuccessfulJobsHistoryLimit = &one
	spec.FailedJobsHistoryLimit = &one

	return &spec, nil
}

// buildCronJobAuthComponents resolves the service-account, env vars, and extra curl args that
// the cron trigger CronJob pod needs to authenticate when function-level authentication is active.
func (lc *lazyClient) buildCronJobAuthComponents(
	ctx context.Context,
	function *nuclioio.NuclioFunction,
	cronTriggerServiceAccount string,
) (serviceAccountName string, automountServiceAccountToken *bool, env []v1.EnvVar, extraCurlArgs []string, err error) {
	if !lc.functionAuthenticationEnabled(function) {
		return
	}

	authMode, err := functionconfig.GetHTTPTriggerMode(function.Spec.Triggers)
	if err != nil {
		// a cron-only function has nothing to authenticate against, so no enrichment is expected
		if errors.Is(err, functionconfig.ErrHTTPTriggerNotFound) {
			lc.logger.DebugWithCtx(ctx, "No HTTP trigger found for cron pod enrichment", "functionName", function.Name)
			return "", nil, nil, nil, nil
		}

		return "", nil, nil, nil, errors.Wrap(err, "Failed to get HTTP trigger auth mode for cron pod enrichment")
	}

	switch auth.AuthenticationMode(authMode) {

	case auth.AuthenticationModeAPI, auth.AuthenticationModeBrowser:
		// Both modes validate the bearer token through the same auth-url flow.
		// Mount the cron trigger's service account so the auth-url accepts the SA
		// bearer token; a function's service account is not on its allow-list.
		projectName, ok := function.Labels[common.NuclioResourceLabelKeyProjectName]
		if !ok {
			return "", nil, nil, nil, errors.New("Function does not have a project label, cannot validate cron trigger service account")
		}

		kubeConfig := lc.platformConfigurationProvider.GetPlatformConfiguration().Kube
		serviceAccountName, err = utils.EnrichAndValidateServiceAccount(ctx,
			lc.kubeClientSet,
			kubeConfig.DefaultCronTriggerServiceAccount,
			kubeConfig.ProjectSecretTemplate,
			"",
			kubeConfig.ProjectSecretAllowedServiceAccountsKey,
			kubeConfig.ProjectSecretForbiddenServiceAccountsKey,
			kubeConfig.DefaultForbiddenServiceAccounts,
			cronTriggerServiceAccount,
			projectName,
			function.Namespace,
			true)
		if err != nil {
			return "", nil, nil, nil, errors.Wrap(err, "Failed to enrich and validate cron trigger service account")
		}

		trueVal := true
		automountServiceAccountToken = &trueVal
		// curl 8.3+: read SA token from the projected volume file and inject it as a bearer header
		// without ever writing it into a shell command (exec form is preserved).
		// :trim strips the trailing newline that token files commonly carry.
		extraCurlArgs = append(extraCurlArgs,
			"--variable", "token@"+serviceaccounttoken.DefaultTokenPath,
			"--expand-header", headers.AuthorizationHeader+": "+authutils.BearerPrefix+"{{token:trim}}",
			"--header", fmt.Sprintf("%s: %s", headers.IguazioAuthenticatorKind, "sa"),
		)

	case auth.AuthenticationModeExternal:
		// cron on an external function is rejected at deploy; a cron job built here would have no way to authenticate
		lc.logger.WarnWithCtx(ctx,
			"Cron trigger is not supported on a function with external authentication",
			"functionName", function.Name)

	case auth.AuthenticationModeBasicAuth:
		httpTrigger, triggerErr := functionconfig.GetHTTPTrigger(function.Spec.Triggers)
		if triggerErr != nil {
			return "", nil, nil, nil, errors.Wrap(triggerErr, "Failed to get HTTP trigger for cron basicAuth enrichment")
		}
		authConfig, configErr := auth.FunctionAuthConfigFromAttributes(httpTrigger.Attributes, auth.AuthenticationModeBasicAuth)
		if configErr != nil {
			return "", nil, nil, nil, errors.Wrap(configErr, "Failed to decode basicAuth config for cron pod enrichment")
		}

		usernameEnvVar := v1.EnvVar{
			Name:  cronTriggerBasicAuthUsernameEnvVar,
			Value: authConfig.BasicAuthUsername,
		}
		passwordEnvVar := v1.EnvVar{Name: cronTriggerBasicAuthPasswordEnvVar}
		if strings.HasPrefix(authConfig.BasicAuthPassword, functionconfig.ReferencePrefix) {
			// Password was scrubbed: read it from the function's dedicated Kubernetes Secret
			// via a secretKeyRef so it never appears in the pod spec or env dump.
			secretName, secretErr := lc.getFunctionSecretName(ctx, function)
			if secretErr != nil {
				return "", nil, nil, nil, errors.Wrap(secretErr, "Failed to get function secret name for cron basicAuth enrichment")
			}
			scrubber := functionconfig.NewScrubber(lc.logger, nil, nil)
			passwordEnvVar.ValueFrom = &v1.EnvVarSource{
				SecretKeyRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: secretName},
					Key:                  scrubber.EncodeSecretKey(authConfig.BasicAuthPassword),
				},
			}
		} else {
			passwordEnvVar.Value = authConfig.BasicAuthPassword
		}
		env = []v1.EnvVar{usernameEnvVar, passwordEnvVar}
		// curl 8.3+: import credentials from env vars and pass them as HTTP Basic auth.
		// The env vars hold the plaintext (or are populated from the secret at pod startup),
		// so credentials never appear as literal argv tokens.
		extraCurlArgs = append(extraCurlArgs,
			"--variable", "%"+cronTriggerBasicAuthUsernameEnvVar,
			"--variable", "%"+cronTriggerBasicAuthPasswordEnvVar,
			"--expand-user", fmt.Sprintf("{{%s}}:{{%s}}", cronTriggerBasicAuthUsernameEnvVar, cronTriggerBasicAuthPasswordEnvVar),
		)
	}
	return
}

func (lc *lazyClient) normalizeCronTriggerScheduleInput(schedule string) (string, error) {

	splittedSchedule := strings.Split(schedule, " ")

	// if schedule is of length 5, do nothing
	if len(splittedSchedule) == 5 {
		return schedule, nil
	}

	// normalizes cron schedules of length 6 to be of length 5 (removes the seconds slot)
	if len(splittedSchedule) != 6 {
		return "", errors.New(fmt.Sprintf("Unexpected cron schedule syntax: %s. (expects standard UNIX cron schedule)", schedule))
	}

	return strings.Join(splittedSchedule[1:6], " "), nil
}

func (lc *lazyClient) populateIngressConfig(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	meta *metav1.ObjectMeta,
	spec *networkingv1.IngressSpec) error {
	meta.Annotations = make(map[string]string)

	platformConfig := lc.platformConfigurationProvider.GetPlatformConfiguration()

	// get the first HTTP trigger and look for annotations that we shove to the ingress
	// there should only be 0 or 1. if there are more, just take the first
	for _, httpTrigger := range functionconfig.GetTriggersByKind(function.Spec.Triggers, "http") {

		// set annotations
		if httpTrigger.Annotations != nil {
			meta.Annotations = httpTrigger.Annotations
		}

		// ignore any other http triggers, validation should catch that
		break
	}

	// Check if function is a scale to zero candidate
	//			is not disabled
	//			is not in imported state
	//			has minimum replicas == 0
	//			has maximum replicas >  0
	if !function.Spec.Disable &&
		function.Status.State != functionconfig.FunctionStateImported &&
		function.GetComputedMinReplicas() == 0 &&
		function.GetComputedMaxReplicas() > 0 {

		// enrich if not exists
		for key, value := range platformConfig.ScaleToZero.HTTPTriggerIngressAnnotations {
			if _, ok := meta.Annotations[key]; !ok {
				meta.Annotations[key] = value
			}
		}
	}

	// enrich with default ingress annotations
	for key, value := range platformConfig.Kube.DefaultHTTPIngressAnnotations {

		// selectively take only undefined annotations
		if _, found := meta.Annotations[key]; !found {
			meta.Annotations[key] = value
		}
	}

	if _, exists := meta.Annotations[annotations.NginxSSLRedirect]; !exists &&
		platformConfig.IngressConfig.EnableSSLRedirect {
		meta.Annotations[annotations.NginxSSLRedirect] = "true"
	}

	// stamp current version for upgrade-reconcile detection
	meta.Annotations[common.NuclioAnnotationKeyVersion] = common.GetNuclioVersion()

	// clear out existing so that we don't keep adding rules
	spec.Rules = []networkingv1.IngressRule{}
	spec.TLS = []networkingv1.IngressTLS{}

	ingresses := functionconfig.GetFunctionIngresses(nuclio.NuclioioToFunctionConfig(function))
	for _, ingress := range ingresses {

		if err := lc.enrichIngressWithDefaultValues(&ingress); err != nil {
			return errors.Wrap(err, "Failed to enrich ingress with default values")
		}

		if err := lc.addIngressToSpec(ctx, &ingress, functionLabels, function, spec); err != nil {
			return errors.Wrap(err, "Failed to add ingress to spec")
		}
	}
	return nil
}

func (lc *lazyClient) formatIngressPattern(ingressPattern string,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction) (string, error) {

	if !strings.HasPrefix(ingressPattern, "/") {
		ingressPattern = "/" + ingressPattern
	}

	parsedTemplate, err := template.New("test").Parse(ingressPattern)
	if err != nil {
		return "", errors.Wrap(err, "Failed to parse template")
	}

	ingressPatternBuffer := bytes.Buffer{}

	templateVars := struct {
		Name      string
		Namespace string
		Version   string
	}{
		Name:      function.Name,
		Namespace: function.Namespace,
		Version:   functionLabels[common.NuclioLabelKeyFunctionVersion],
	}

	if err := parsedTemplate.Execute(&ingressPatternBuffer, templateVars); err != nil {
		return "", errors.Wrap(err, "Failed to execute parsed template")
	}

	return ingressPatternBuffer.String(), nil
}

func (lc *lazyClient) addIngressToSpec(ctx context.Context,
	ingress *functionconfig.Ingress,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	spec *networkingv1.IngressSpec) error {

	lc.logger.DebugWithCtx(ctx,
		"Adding ingress",
		"functionName", function.Name,
		"ingressName", kube.IngressNameFromFunctionName(function.Name),
		"labels", functionLabels,
		"host", ingress.Host,
		"paths", ingress.Paths,
		"TLS", ingress.TLS,
		"IngressClassName", ingress.IngressClassName)

	ingressRule := networkingv1.IngressRule{
		Host: ingress.Host,
	}

	if ingress.IngressClassName != "" {
		spec.IngressClassName = &ingress.IngressClassName
	}

	ingressRule.HTTP = &networkingv1.HTTPIngressRuleValue{}

	// populate the ingress rule value
	for _, path := range ingress.Paths {
		formattedPath, err := lc.formatIngressPattern(path, functionLabels, function)
		if err != nil {
			return errors.Wrap(err, "Failed to format ingress pattern")
		}

		// TODO: make pathType configurable - via function (or trigger) annotation or platform configuration
		if ingress.PathType == "" {
			ingress.PathType = networkingv1.PathTypeImplementationSpecific
		}

		httpIngressPath := networkingv1.HTTPIngressPath{
			Path:     formattedPath,
			PathType: &ingress.PathType,
			Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{
					Name: kube.ServiceNameFromFunctionName(function.Name),
					Port: networkingv1.ServiceBackendPort{
						Name: abstract.FunctionContainerHTTPPortName,
					},
				},
			},
		}

		// add path
		ingressRule.HTTP.Paths = append(ingressRule.HTTP.Paths, httpIngressPath)

		// add TLS if such exists
		if ingress.TLS.SecretName != "" {
			ingressTLS := networkingv1.IngressTLS{}
			ingressTLS.SecretName = ingress.TLS.SecretName
			ingressTLS.Hosts = ingress.TLS.Hosts

			spec.TLS = append(spec.TLS, ingressTLS)
		}
	}

	spec.Rules = append(spec.Rules, ingressRule)

	return nil
}

func (lc *lazyClient) populateDeploymentContainer(ctx context.Context,
	functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	container *v1.Container) {

	container.Image = function.Spec.Image
	container.Resources = function.Spec.Resources
	lc.platformConfigurationProvider.GetPlatformConfiguration().EnrichFunctionContainerResources(ctx,
		lc.logger,
		&container.Resources)

	container.Env = lc.getFunctionEnvironment(functionLabels, function)
	if function.Spec.EnvFrom != nil {
		container.EnvFrom = function.Spec.EnvFrom
	}

	// re-derive the ports from scratch: on update this container is the one read back from the existing
	// deployment, so appending to whatever it already carries would both
	// accumulate duplicates and keep ports that no longer apply
	container.Ports = []v1.ContainerPort{
		{
			Name:          abstract.FunctionContainerHTTPPortName,
			ContainerPort: abstract.FunctionContainerHTTPPort,
			Protocol:      v1.ProtocolTCP,
		},
	}

	// iterate through metric sinks. if prometheus pull is configured, add containerMetricPort
	if lc.functionsHaveMetricSink(lc.platformConfigurationProvider.GetPlatformConfiguration(), "prometheusPull") {
		container.Ports = append(container.Ports, v1.ContainerPort{
			Name:          abstract.FunctionContainerMetricPortName,
			ContainerPort: abstract.FunctionContainerMetricPort,
			Protocol:      v1.ProtocolTCP,
		})
	}

	// enrichment ensures backward compatibility for functions created with controller versions < v1.14.5, where probes may be nil
	defaultPlatformConfiguration := platformconfig.GetDefaultPlatformConfiguration()
	utils.EnrichProbe(&function.Spec.ReadinessProbe, defaultPlatformConfiguration.Kube.DefaultReadinessProbe)
	utils.EnrichProbe(&function.Spec.LivenessProbe, defaultPlatformConfiguration.Kube.DefaultLivenessProbe)

	// readiness goes through the auth-proxy when one fronts the function, so the pod turns ready only once
	// both the proxy and the processor serve.
	// Liveness stays direct on the health check port, so a proxy fault never restarts the function container.
	readinessProbePort := abstract.FunctionContainerHTTPPort
	if lc.functionAuthenticationEnabled(function) {
		readinessProbePort = abstract.AuthProxyProcessorListenPort
	}

	container.ReadinessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			HTTPGet: &v1.HTTPGetAction{
				Port: intstr.FromInt(readinessProbePort),
				Path: http.InternalHealthPath,
			},
		},
		InitialDelaySeconds: function.Spec.ReadinessProbe.InitialDelaySeconds,
		TimeoutSeconds:      function.Spec.ReadinessProbe.TimeoutSeconds,
		PeriodSeconds:       function.Spec.ReadinessProbe.PeriodSeconds,
		FailureThreshold:    function.Spec.ReadinessProbe.FailureThreshold,
	}

	container.LivenessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{
			HTTPGet: &v1.HTTPGetAction{
				Port: intstr.FromInt(abstract.FunctionContainerHealthCheckHTTPPort),
				Path: "/live",
			},
		},
		InitialDelaySeconds: function.Spec.LivenessProbe.InitialDelaySeconds,
		TimeoutSeconds:      function.Spec.LivenessProbe.TimeoutSeconds,
		PeriodSeconds:       function.Spec.LivenessProbe.PeriodSeconds,
		FailureThreshold:    function.Spec.LivenessProbe.FailureThreshold,
	}

	// always pull is the default since each create / update will trigger a rollingupdate including
	// pulling the image. this is because the tag of the image doesn't change between revisions of the function
	if function.Spec.ImagePullPolicy == "" {
		container.ImagePullPolicy = v1.PullAlways
	} else {
		container.ImagePullPolicy = function.Spec.ImagePullPolicy
	}
}

func (lc *lazyClient) populateConfigMap(functionLabels labels.Set,
	function *nuclioio.NuclioFunction,
	configMap *v1.ConfigMap) error {

	// create a processor configMap writer
	// TODO: abstract this so that controller isn't bound to a processor?
	configWriter, err := processorconfig.NewWriter()
	if err != nil {
		return errors.Wrap(err, "Failed to create processor configuration writer")
	}

	// create configMap contents - generate a processor configuration based on the function CR
	configMapContents := bytes.Buffer{}

	if err := configWriter.Write(&configMapContents, &processor.Configuration{
		Config: functionconfig.Config{
			Meta: functionconfig.Meta{
				Name:        function.Name,
				Namespace:   function.Namespace,
				Labels:      functionLabels,
				Annotations: function.Annotations,
			},
			Spec: function.Spec,
		},
	}); err != nil {

		return errors.Wrap(err, "Failed to write configuration")
	}

	*configMap = v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kube.ConfigMapNameFromFunctionName(function.Name),
			Namespace: function.Namespace,
			Labels:    functionLabels,
		},
		Data: map[string]string{
			"processor.yaml": configMapContents.String(),
		},
	}

	return nil
}

func (lc *lazyClient) getFunctionVolumeAndMounts(ctx context.Context,
	function *nuclioio.NuclioFunction) ([]v1.Volume, []v1.VolumeMount, error) {
	trueVal := true
	var configVolumes []functionconfig.Volume
	var filteredFunctionVolumes []functionconfig.Volume

	processorConfigVolumeName := "processor-config-volume"
	platformConfigVolumeName := "platform-config-volume"

	// processor configuration
	processorConfigVolume := functionconfig.Volume{}
	processorConfigVolume.Volume.Name = processorConfigVolumeName
	processorConfigMapVolumeSource := v1.ConfigMapVolumeSource{}
	processorConfigMapVolumeSource.Name = kube.ConfigMapNameFromFunctionName(function.Name)
	processorConfigVolume.Volume.ConfigMap = &processorConfigMapVolumeSource
	processorConfigVolume.VolumeMount.Name = processorConfigVolumeName
	processorConfigVolume.VolumeMount.MountPath = "/etc/nuclio/config/processor"

	// platform configuration
	platformConfigVolume := functionconfig.Volume{}
	platformConfigVolume.Volume.Name = platformConfigVolumeName
	platformConfigMapVolumeSource := v1.ConfigMapVolumeSource{}
	platformConfigMapVolumeSource.Name = lc.platformConfigurationProvider.GetPlatformConfigurationName()
	platformConfigMapVolumeSource.Optional = &trueVal
	platformConfigVolume.Volume.ConfigMap = &platformConfigMapVolumeSource
	platformConfigVolume.VolumeMount.Name = platformConfigVolumeName
	platformConfigVolume.VolumeMount.MountPath = "/etc/nuclio/config/platform"

	// ignore HostPath volumes
	for _, configVolume := range function.Spec.Volumes {
		if configVolume.Volume.HostPath != nil {
			lc.logger.WarnWithCtx(ctx, "Ignoring volume. HostPath volumes are now deprecated",
				"configVolume",
				configVolume)

		} else {
			filteredFunctionVolumes = append(filteredFunctionVolumes, configVolume)
		}
	}
	function.Spec.Volumes = filteredFunctionVolumes

	// merge volumes from function spec, use deep copy to avoid mutating the original
	for _, volume := range function.Spec.Volumes {
		configVolumeCopy := volume.Volume.DeepCopy()
		configVolumeMountCopy := volume.VolumeMount.DeepCopy()
		configVolumes = append(configVolumes, functionconfig.Volume{
			Volume:      *configVolumeCopy,
			VolumeMount: *configVolumeMountCopy,
		})
	}

	// merge injected configuration
	configVolumes = append(configVolumes, processorConfigVolume)
	configVolumes = append(configVolumes, platformConfigVolume)

	var volumes []v1.Volume
	var volumeMounts []v1.VolumeMount

	// using maps to eliminate duplicates where user use the same volume to be mounted by multiple volume mounts
	// e.g.: volume config-map X, mount it twice to different paths
	volumeNameToVolume := map[string]v1.Volume{}
	volumeNameToVolumeMounts := map[string][]v1.VolumeMount{}

	for _, configVolume := range configVolumes {
		if configVolume.Volume.FlexVolume != nil && configVolume.Volume.FlexVolume.Driver == functionconfig.SecretTypeV3ioFuse {

			// add secret ref to the volume if access key is scrubbed
			accessKey, accessKeyExists := configVolume.Volume.FlexVolume.Options["accessKey"]
			if accessKeyExists && strings.HasPrefix(accessKey, functionconfig.ReferencePrefix) {

				// get the flex volume secret name
				volumeName := configVolume.Volume.Name
				secretName, err := lc.getFlexVolumeSecretName(ctx, function, volumeName)
				if err != nil {
					lc.logger.WarnWithCtx(ctx,
						"Failed to get flex volume secret name for access key value",
						"err", err.Error(),
						"volumeName", configVolume.Volume.Name,
						"functionName", function.Name)
					return nil, nil, errors.Wrap(err, "Failed to get flex volume secret name for access key value")
				}

				// add secret ref to the flex volume
				configVolume.Volume.FlexVolume.SecretRef = &v1.LocalObjectReference{
					Name: secretName,
				}

				// remove access key from the flex volume options, so the volume will read it from the secret
				// and not try to use the $ref from the options as the access key
				delete(configVolume.Volume.FlexVolume.Options, "accessKey")
			}
		}

		lc.logger.DebugWithCtx(ctx,
			"Adding volume",
			"configVolume", configVolume,
			"functionName", function.Name)

		// volume name is unique per its volume instance
		volumeNameToVolume[configVolume.Volume.Name] = configVolume.Volume

		// same volume name can be shared by n volume mounts
		volumeNameToVolumeMounts[configVolume.Volume.Name] = append(volumeNameToVolumeMounts[configVolume.Volume.Name],
			configVolume.VolumeMount)
	}

	// volume the function secret as optional
	secretVolumeName := "function-secret"
	secretName, err := lc.getFunctionSecretName(ctx, function)
	if err != nil {

		// if the function doesn't have a secret, it's ok
		if strings.Contains(err.Error(), "not found") ||
			strings.Contains(errors.Cause(err).Error(), "not found") {
			lc.logger.DebugWithCtx(ctx,
				"Function secret not found, continuing",
				"functionName", function.Name)
		} else {
			return nil, nil, errors.Wrap(err, "Failed to get function secret name")
		}
	}
	if secretName != "" {
		lc.logger.DebugWithCtx(ctx,
			"Adding function secret volume",
			"secretName", secretName,
			"functionName", function.Name)
		volumeNameToVolume[secretVolumeName] = v1.Volume{
			Name: secretVolumeName,
			VolumeSource: v1.VolumeSource{
				Secret: &v1.SecretVolumeSource{
					SecretName: secretName,
				},
			},
		}
		volumeNameToVolumeMounts[secretVolumeName] = append(volumeNameToVolumeMounts[secretVolumeName], v1.VolumeMount{
			Name:      secretVolumeName,
			MountPath: functionconfig.FunctionSecretMountPath,
			ReadOnly:  true,
		})

		// set an env var to tell the processor to restore the function config from the mounted secret
		restoreFunctionConfigFromSecretEnvVar := v1.EnvVar{
			Name:  common.RestoreConfigFromSecretEnvVar,
			Value: "true",
		}
		if !common.EnvInSlice(restoreFunctionConfigFromSecretEnvVar, function.Spec.Env) {
			function.Spec.Env = append(function.Spec.Env, restoreFunctionConfigFromSecretEnvVar)
		} else {

			// set the value to true
			for envIndex, envVar := range function.Spec.Env {
				if envVar.Name == restoreFunctionConfigFromSecretEnvVar.Name {
					function.Spec.Env[envIndex].Value = restoreFunctionConfigFromSecretEnvVar.Value
				}
			}
		}
	}

	for _, volume := range volumeNameToVolume {
		volumes = append(volumes, volume)
	}

	for _, volumeVolumeMounts := range volumeNameToVolumeMounts {
		volumeMounts = append(volumeMounts, volumeVolumeMounts...)
	}

	// kubernetes is sensitive to list order.
	// avoid deployment from being re-applied by order volumes and volume mounts by name
	sort.Slice(volumes, func(i, j int) bool {
		return volumes[i].Name < volumes[j].Name
	})
	sort.Slice(volumeMounts, func(i, j int) bool {
		return volumeMounts[i].Name < volumeMounts[j].Name
	})

	// flatten and return as list of instances
	return volumes, volumeMounts, nil
}

// getFlexVolumeSecretName returns the secret name for a given flex volume
func (lc *lazyClient) getFlexVolumeSecretName(ctx context.Context, function *nuclioio.NuclioFunction, volumeName string) (string, error) {
	secrets, err := lc.getFunctionSecrets(ctx, function)
	if err != nil {
		return "", errors.Wrap(err, "Failed to get secrets")
	}

	mostRecentSecretCreationTime := metav1.Time{}
	secretName := ""

	for _, secret := range secrets {
		if secret.Labels[common.NuclioResourceLabelKeyVolumeName] == volumeName {
			if secret.CreationTimestamp.After(mostRecentSecretCreationTime.Time) {
				mostRecentSecretCreationTime = secret.CreationTimestamp
				secretName = secret.Name
			}
		}
	}

	if secretName == "" {
		return "", errors.New("No secret found for volume")
	}

	return secretName, nil
}

// getSecretName returns the function secret name
func (lc *lazyClient) getFunctionSecretName(ctx context.Context, function *nuclioio.NuclioFunction) (string, error) {
	secrets, err := lc.getFunctionSecrets(ctx, function)
	if err != nil {
		return "", errors.Wrap(err, "Failed to get secrets")
	}

	mostRecentSecretCreationTime := metav1.Time{}
	secretName := ""

	// find the most recent function secret
	for _, secret := range secrets {
		if !strings.HasPrefix(secret.Name, functionconfig.NuclioFlexVolumeSecretNamePrefix) {
			if secret.CreationTimestamp.After(mostRecentSecretCreationTime.Time) {
				mostRecentSecretCreationTime = secret.CreationTimestamp
				secretName = secret.Name
			}
		}
	}

	if secretName == "" {
		return "", errors.New("Function secret not found")
	}

	return secretName, nil

}

// getSecretName returns the secret name for either a function or a flex volume
func (lc *lazyClient) getFunctionSecrets(ctx context.Context, function *nuclioio.NuclioFunction) ([]v1.Secret, error) {

	// get the function secrets
	secretList, err := lc.kubeClientSet.ListSecrets(ctx, function.Namespace, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, function.Name),
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to list function secrets")
	}

	// if there are no secrets with the label selector, return error
	if len(secretList.Items) == 0 {
		return nil, errors.New("Function secrets not found")
	}

	return secretList.Items, nil
}

// deleteFunctionSecrets deletes the function's secrets
func (lc *lazyClient) deleteFunctionReplicaSets(ctx context.Context, functionName, namespace string) error {
	lc.logger.DebugWithCtx(ctx, "Deleting function replica sets", "functionName", functionName)
	if err := lc.kubeClientSet.DeleteCollectionReplicaSets(ctx,
		namespace,
		metav1.DeleteOptions{},
		metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName),
		}); err != nil {
		return errors.Wrapf(err, "Failed to delete replica sets for function %s", functionName)
	}
	return nil
}

func (lc *lazyClient) deleteFunctionPods(ctx context.Context, functionName, namespace string, deleteOptions metav1.DeleteOptions) error {
	lc.logger.DebugWithCtx(ctx, "Deleting function pods",
		"functionName", functionName,
		"gracePeriodSeconds", deleteOptions.GracePeriodSeconds)
	if err := lc.kubeClientSet.DeleteCollectionPods(ctx,
		namespace,
		deleteOptions,
		metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName),
		}); err != nil {
		return errors.Wrapf(err, "Failed to delete pods for function %s", functionName)
	}
	return nil
}

func (lc *lazyClient) deleteFunctionSecrets(ctx context.Context, functionName, namespace string) error {

	// function can have multiple secrets, in case a flex volume exists
	// delete all of them
	if err := lc.kubeClientSet.DeleteCollectionSecrets(ctx,
		namespace,
		metav1.DeleteOptions{},
		metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName),
		}); err != nil {
		lc.logger.WarnWithCtx(ctx,
			"Failed to delete function secrets",
			"functionName", functionName,
			"err", err)
		return errors.Wrapf(err, "Failed to delete secret collection for function %s", functionName)
	}

	return nil
}

func (lc *lazyClient) deleteFunctionEvents(ctx context.Context, functionName string, namespace string) error {

	// create error group
	errGroup, _ := errgroup.WithContext(ctx, lc.logger)

	listOptions := metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", common.NuclioResourceLabelKeyFunctionName, functionName),
	}

	result, err := lc.nuclioClientSet.NuclioV1beta1().NuclioFunctionEvents(namespace).List(ctx, listOptions)
	if err != nil {
		return errors.Wrap(err, "Failed to list function events")
	}

	lc.logger.DebugWithCtx(ctx, "Got function events", "num", len(result.Items))

	for _, functionEvent := range result.Items {
		functionEvent := functionEvent
		errGroup.Go("DeleteEvents", func() error {
			err = lc.nuclioClientSet.NuclioV1beta1().
				NuclioFunctionEvents(namespace).
				Delete(ctx, functionEvent.Name, metav1.DeleteOptions{})
			if err != nil {
				return errors.Wrap(err, "Failed to delete function event")
			}
			return nil
		})
	}

	// wait for all errgroup goroutines
	if err := errGroup.Wait(); err != nil {
		return errors.Wrap(err, "Failed to delete function events")
	}

	return nil
}

func (lc *lazyClient) GetFunctionMetricSpecs(function *nuclioio.NuclioFunction) ([]autosv2.MetricSpec, error) {

	var metricSpecs []autosv2.MetricSpec

	// add custom metrics
	if function.Spec.CustomScalingMetricSpecs != nil {
		metricSpecs = append(metricSpecs, function.Spec.CustomScalingMetricSpecs...)
	}

	if lc.platformConfigurationProvider.GetPlatformConfiguration().AutoScaleMetricsMode ==
		platformconfig.AutoScaleMetricsModeCustom {

		scalingMetricSpecs, err := lc.resolveMetricSpecs(function)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to resolve metric specs")
		}
		if len(scalingMetricSpecs) > 0 {
			metricSpecs = append(metricSpecs, scalingMetricSpecs...)
		}
	}

	// if we have custom metrics, we don't add the default metric
	if len(metricSpecs) > 0 {
		return metricSpecs, nil
	}

	// for backwards compatibility, if no custom metrics are specified, use targetCPU and default metric
	targetCPU := int32(function.Spec.TargetCPU)
	if targetCPU == 0 {
		targetCPU = abstract.DefaultTargetCPU
	}

	platformConfig := lc.platformConfigurationProvider.GetPlatformConfiguration()
	if lc.functionsHaveAutoScaleMetrics(platformConfig) {
		targetValue, err := apiresource.ParseQuantity(platformConfig.AutoScale.TargetValue)
		if err != nil {
			return metricSpecs, errors.Wrap(err, "Failed to parse target value for auto scale")
		}

		// special cases for k8s resources that are supplied by regular metric server, excluding cpu
		if lc.getMetricResourceByName(platformConfig.AutoScale.MetricName) != "" {
			metricSpecs = []autosv2.MetricSpec{
				{
					Type: "Resource",
					Resource: &autosv2.ResourceMetricSource{
						Name: lc.getMetricResourceByName(platformConfig.AutoScale.MetricName),
						Target: autosv2.MetricTarget{
							Type:         autosv2.AverageValueMetricType,
							AverageValue: &targetValue,
						},
					},
				},
			}
		} else {
			metricSpecs = []autosv2.MetricSpec{
				{
					Type: "Pods",
					Pods: &autosv2.PodsMetricSource{
						Metric: autosv2.MetricIdentifier{
							Name: platformConfig.AutoScale.MetricName,
						},
						Target: autosv2.MetricTarget{
							Type:         autosv2.AverageValueMetricType,
							AverageValue: &targetValue,
						},
					},
				},
			}
		}

		// a bug/unexpected feature in hpa doesn't allow for both custom metrics and resource metrics
	} else {

		// special case, keep support for target cpu in percentage
		metricSpecs = append(metricSpecs, autosv2.MetricSpec{
			Type: "Resource",
			Resource: &autosv2.ResourceMetricSource{
				Name: v1.ResourceCPU,
				Target: autosv2.MetricTarget{
					Type:               autosv2.UtilizationMetricType,
					AverageUtilization: &targetCPU,
				},
			},
		})
	}

	return metricSpecs, nil
}

func (lc *lazyClient) resolveMetricSpecs(function *nuclioio.NuclioFunction) ([]autosv2.MetricSpec, error) {

	metricSpecs, err := lc.generateMetricSpecFromAutoScaleMetrics(function.Spec.AutoScaleMetrics)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to generate metric specs from autoscale metrics")
	}

	if function.Spec.CustomScalingMetricSpecs != nil {
		metricSpecs = append(metricSpecs, function.Spec.CustomScalingMetricSpecs...)
	}

	return metricSpecs, nil
}

func (lc *lazyClient) generateMetricSpecFromAutoScaleMetrics(autoScaleMetrics []functionconfig.AutoScaleMetric) ([]autosv2.MetricSpec, error) {

	var metricSpecs []autosv2.MetricSpec
	var metricSpec autosv2.MetricSpec
	for _, autoscaleMetric := range autoScaleMetrics {
		switch autoscaleMetric.SourceType {
		case autosv2.ResourceMetricSourceType:
			targetAverageUtilization := int32(autoscaleMetric.Threshold)
			metricSpec = autosv2.MetricSpec{
				Type: autoscaleMetric.SourceType,
				Resource: &autosv2.ResourceMetricSource{
					Name: v1.ResourceName(autoscaleMetric.MetricName),
					Target: autosv2.MetricTarget{
						Type:               autosv2.UtilizationMetricType,
						AverageUtilization: &targetAverageUtilization,
					},
				},
			}
		case autosv2.PodsMetricSourceType:
			quantity, err := apiresource.ParseQuantity(strconv.Itoa(autoscaleMetric.Threshold))
			if err != nil {
				return nil, errors.Wrap(err, "Failed to parse quantity")
			}
			metricSpec = autosv2.MetricSpec{
				Type: autoscaleMetric.SourceType,
				Pods: &autosv2.PodsMetricSource{
					Metric: autosv2.MetricIdentifier{
						Name: fmt.Sprintf("%s_per_%s", autoscaleMetric.MetricName, autoscaleMetric.WindowSize),
					},
					Target: autosv2.MetricTarget{
						Type:         autosv2.AverageValueMetricType,
						AverageValue: &quantity,
					},
				},
			}

		case autosv2.ExternalMetricSourceType:
			quantity, err := apiresource.ParseQuantity(strconv.Itoa(autoscaleMetric.Threshold))
			if err != nil {
				return nil, errors.Wrap(err, "Failed to parse quantity")
			}
			metricSpec = autosv2.MetricSpec{
				Type: autoscaleMetric.SourceType,
				External: &autosv2.ExternalMetricSource{
					Metric: autosv2.MetricIdentifier{
						Name: fmt.Sprintf("%s_per_%s", autoscaleMetric.MetricName, autoscaleMetric.WindowSize),
					},
					Target: autosv2.MetricTarget{
						Type:  autosv2.ValueMetricType,
						Value: &quantity,
					},
				},
			}
		default:
			return nil, errors.Errorf("Unknown metric type: %s", autoscaleMetric.SourceType)
		}

		metricSpecs = append(metricSpecs, metricSpec)

	}

	return metricSpecs, nil
}

func (lc *lazyClient) getMetricResourceByName(resourceName string) v1.ResourceName {
	switch resourceName {
	case "memory":
		return v1.ResourceMemory
	case "alpha.kubernetes.io/nvidia-gpu":
		return v1.ResourceName(resourceName)
	case functionconfig.NvidiaGPUResourceName:
		return v1.ResourceName(resourceName)
	case "ephemeral-storage":
		return v1.ResourceEphemeralStorage
	case "storage":
		return v1.ResourceStorage
	default:
		return ""
	}
}

func (lc *lazyClient) resolveFailFast(ctx context.Context,
	podsList *v1.PodList,
	functionResourcesCreateOrUpdateTimestamp time.Time) (functionconfig.FunctionState, error) {

	var pods []v1.Pod
	for _, pod := range podsList.Items {

		// skip irrelevant pods (leftovers of previous function deployments)
		// (subtract 2 seconds from create/update timestamp because of ms accuracy loss of pod.creationTimestamp)
		if !pod.GetCreationTimestamp().After(functionResourcesCreateOrUpdateTimestamp.Add(-2 * time.Second)) {
			continue
		}
		pods = append(pods, pod)
	}

	// infer from the pod statuses if the function deployment had failed
	// failure of one pod is enough to tell that the deployment had failed
	for _, pod := range pods {

		for _, containerStatus := range pod.Status.ContainerStatuses {

			// check if the container is on a crashLoopBackoff
			if containerStatus.State.Waiting != nil && containerStatus.State.Waiting.Reason == "CrashLoopBackOff" {
				return functionconfig.FunctionStateUnhealthy, errors.Errorf("NuclioFunction pod (%s) is in a crash loop; container: %s",
					pod.Name,
					containerStatus.Name)
			}
		}
	}

	// check each pod's conditions to determine if there is at least one unschedulable pod
	errGroup, errGroupCtx := errgroup.WithContext(ctx, lc.logger)
	lock := sync.Mutex{}
	scaleUpOccurred := false
	for _, pod := range pods {
		pod := pod
		for _, condition := range pod.Status.Conditions {

			// check if the pod is in pending state, and the reason is that it is unschedulable
			// (meaning no k8s node can currently run it, because of insufficient resources etc..)
			if pod.Status.Phase == v1.PodPending && condition.Reason == "Unschedulable" {

				errGroup.Go("WaitAndCheckAutoScaleEvents", func() error {

					lc.logger.DebugWithCtx(errGroupCtx,
						"Waiting for autoscale evaluation",
						"nodeScaleUpSleepTimeout", lc.nodeScaleUpSleepTimeout.String(),
						"podName", pod.Name)
					time.Sleep(lc.nodeScaleUpSleepTimeout)

					// check if the pod is unschedulable due to scaling up
					triggeredScaleUp, err := lc.isPodAutoScaledUp(errGroupCtx, pod)
					if err != nil {

						// log the error and keep waiting for deployment
						lc.logger.WarnWithCtx(errGroupCtx,
							"Failed to resolve pod autoscaling",
							"podName", pod.Name,
							"err", errors.RootCause(err).Error())
						return nil
					}
					if !triggeredScaleUp {
						return errors.Errorf("NuclioFunction pod (%s) is unschedulable", pod.Name)
					}
					lock.Lock()
					scaleUpOccurred = true
					lock.Unlock()
					return nil
				})
			}
		}
	}
	if err := errGroup.Wait(); err != nil {
		return functionconfig.FunctionStateUnhealthy, errors.Wrap(err, "Failed to verify at least one pod schedulability")
	}
	if scaleUpOccurred {
		lc.logger.DebugWithCtx(ctx, "Pod triggered a scale up. Still waiting for deployment to be available")
	}
	return "", nil
}

func (lc *lazyClient) isPodAutoScaledUp(ctx context.Context, pod v1.Pod) (bool, error) {

	// get pod events to check if pod triggered auto scale
	podEvents, err := lc.kubeClientSet.ListEvents(ctx, pod.Namespace, metav1.ListOptions{
		FieldSelector: fmt.Sprintf("involvedObject.name=%s", pod.Name),
	})
	if err != nil {
		return false, errors.Wrap(err, "Failed to list pod events")
	}
	lc.logger.DebugWithCtx(ctx,
		"Received pod events",
		"podEventsLength", len(podEvents.Items))

	for _, event := range podEvents.Items {

		if event.Source.Component == "cluster-autoscaler" {

			// check autoscaler event reasons according to:
			// https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/FAQ.md#what-events-are-emitted-by-ca
			switch event.Reason {
			case "TriggeredScaleUp":
				lc.logger.InfoWithCtx(ctx,
					"Nuclio function pod has triggered a node scale up",
					"podName", pod.Name)
				return true, nil
			case "NotTriggerScaleUp":
				lc.logger.DebugWithCtx(ctx,
					"Couldn't find node group that can be scaled up to make this pod schedulable",
					"podName", pod.Name)
				return false, nil
			case "ScaleDown":
				lc.logger.DebugWithCtx(ctx,
					"Pod is evicted as part of scale down",
					"podName", pod.Name)
				return false, nil
			}
		}
	}
	return false, nil
}

func (lc *lazyClient) enrichIngressWithDefaultValues(ingress *functionconfig.Ingress) error {

	platformConfig := lc.platformConfigurationProvider.GetPlatformConfiguration()

	// enrich with default ingress tls if exists
	if ingress.TLS.SecretName == "" && platformConfig.IngressConfig.TLSSecret != "" {
		ingress.TLS.Hosts = []string{ingress.Host}
		ingress.TLS.SecretName = platformConfig.IngressConfig.TLSSecret
	}

	if ingress.IngressClassName == "" && platformConfig.Kube.DefaultHTTPIngressClassName != "" {
		ingress.IngressClassName = platformConfig.Kube.DefaultHTTPIngressClassName
	}

	return nil
}

//
// Resources
//

type lazyResources struct {
	deployment              *appsv1.Deployment
	configMap               *v1.ConfigMap
	service                 *v1.Service
	horizontalPodAutoscaler *autosv2.HorizontalPodAutoscaler
	ingress                 *networkingv1.Ingress
	cronJobs                []*batchv1.CronJob
}

// Deployment returns the deployment
func (lr *lazyResources) Deployment() (*appsv1.Deployment, error) {
	return lr.deployment, nil
}

// ConfigMap returns the configmap
func (lr *lazyResources) ConfigMap() (*v1.ConfigMap, error) {
	return lr.configMap, nil
}

// Service returns the service
func (lr *lazyResources) Service() (*v1.Service, error) {
	return lr.service, nil
}

// HorizontalPodAutoscaler returns the hpa
func (lr *lazyResources) HorizontalPodAutoscaler() (*autosv2.HorizontalPodAutoscaler, error) {
	return lr.horizontalPodAutoscaler, nil
}

// Ingress returns the ingress
func (lr *lazyResources) Ingress() (*networkingv1.Ingress, error) {
	return lr.ingress, nil
}

// CronJobs returns the cron job
func (lr *lazyResources) CronJobs() ([]*batchv1.CronJob, error) {
	return lr.cronJobs, nil
}
