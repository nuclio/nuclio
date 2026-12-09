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

package nuclio

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	"github.com/nuclio/nuclio/pkg/platform/kube/utils"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"github.com/nuclio/nuclio-sdk-go"
	"k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

const MaxLogLines = 100

type Deployer struct {
	logger                logger.Logger
	consumer              *Consumer
	platform              platform.Platform
	scrubber              *functionconfig.Scrubber
	defaultRunRegistryURL string
}

func NewDeployer(parentLogger logger.Logger, consumer *Consumer, platform platform.Platform, defaultRunRegistryURL string) (*Deployer, error) {
	newDeployer := &Deployer{
		logger:                parentLogger.GetChild("deployer"),
		platform:              platform,
		consumer:              consumer,
		scrubber:              platform.GetFunctionScrubber(),
		defaultRunRegistryURL: defaultRunRegistryURL,
	}

	return newDeployer, nil
}

func (d *Deployer) CreateOrUpdateFunction(ctx context.Context,
	functionInstance *nuclioio.NuclioFunction,
	createFunctionOptions *platform.CreateFunctionOptions,
	functionStatus *functionconfig.Status) (*nuclioio.NuclioFunction, error) {

	var err error

	// boolean which indicates whether the function exists or not
	// the function will be created if it doesn't exit, otherwise it will be updated
	functionExists := functionInstance != nil

	createFunctionOptions.Logger.DebugWithCtx(ctx,
		"Creating/updating function",
		"functionExists", functionExists,
		"functionInstance", functionInstance)

	if !functionExists {
		functionInstance = &nuclioio.NuclioFunction{}
		functionInstance.Status.State = functionconfig.FunctionStateWaitingForResourceConfiguration
	} else {
		functionStatus.InternalInvocationURLs = functionInstance.Status.InternalInvocationURLs
		functionStatus.ExternalInvocationURLs = functionInstance.Status.ExternalInvocationURLs
		functionStatus.HTTPPort = functionInstance.Status.HTTPPort
	}

	// scrub the function config if enabled
	if d.platform.GetConfig().SensitiveFields.MaskSensitiveFields && !functionInstance.Spec.DisableSensitiveFieldsMasking && d.scrubber != nil {

		scrubbedFunctionConfig, err := d.scrubber.ScrubFunctionConfig(ctx, &createFunctionOptions.FunctionConfig)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to scrub function configuration")
		}

		// replace the function config with the scrubbed one
		createFunctionOptions.FunctionConfig = *scrubbedFunctionConfig
	}

	// convert config, status -> function
	if err := d.populateFunction(&createFunctionOptions.FunctionConfig,
		functionStatus,
		functionInstance,
		functionExists); err != nil {
		return nil, errors.Wrap(err, "Failed to populate function")
	}

	createFunctionOptions.Logger.DebugWithCtx(ctx,
		"Populated function with configuration and status",
		"function", functionInstance,
		"functionExists", functionExists)

	// get clientset
	nuclioClientSet, err := d.consumer.getNuclioClientSet(createFunctionOptions.AuthConfig)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get nuclio clientset")
	}

	// if function didn't exist, create. otherwise update
	if !functionExists {
		functionInstance, err = nuclioClientSet.CreateNuclioFunction(ctx, functionInstance.Namespace, functionInstance)
	} else {
		functionInstance, err = nuclioClientSet.UpdateNuclioFunction(ctx, functionInstance.Namespace, functionInstance)
	}
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create/update function")
	}

	return functionInstance, nil
}

func (d *Deployer) Deploy(ctx context.Context,
	functionInstance *nuclioio.NuclioFunction,
	createFunctionOptions *platform.CreateFunctionOptions) (*platform.CreateFunctionResult, *nuclioio.NuclioFunction, string, error) {

	// do the create / update
	// TODO: Infer timestamp from function config (consider create/update scenarios)
	if _, err := d.CreateOrUpdateFunction(ctx,
		functionInstance,
		createFunctionOptions,
		&functionconfig.Status{
			State: functionconfig.FunctionStateWaitingForResourceConfiguration,
		}); err != nil {
		return nil, nil, err.Error(), errors.Wrap(err, "Failed to create function")
	}

	// wait for the function to be ready
	updatedFunctionInstance, err := waitForFunctionReadiness(ctx,
		d.consumer,
		functionInstance.Namespace,
		functionInstance.Name)
	if err != nil {
		defaultContainerName := utils.GetDefaultContainerName(functionInstance.Annotations)
		podLogs, briefErrorsMessage := d.getFunctionPodLogsAndEvents(ctx, functionInstance.Namespace, functionInstance.Name, defaultContainerName)
		return nil, updatedFunctionInstance, briefErrorsMessage, errors.Wrapf(err, "Failed to wait for function readiness.\n%s", podLogs)
	}

	return &platform.CreateFunctionResult{
		Port:           updatedFunctionInstance.Status.HTTPPort,
		FunctionStatus: updatedFunctionInstance.Status,
	}, updatedFunctionInstance, "", nil
}

func (d *Deployer) populateFunction(functionConfig *functionconfig.Config,
	functionStatus *functionconfig.Status,
	functionInstance *nuclioio.NuclioFunction,
	functionExisted bool) error {

	functionInstance.Spec = functionConfig.Spec

	// set meta
	functionInstance.Name = functionConfig.Meta.Name
	functionInstance.Namespace = functionConfig.Meta.Namespace
	functionInstance.Annotations = functionConfig.Meta.Annotations

	// set labels only on function creation (never on update), except the trusted issuer label
	if !functionExisted {
		functionInstance.Labels = functionConfig.Meta.Labels
	}

	// trusted issuer label is set on every deploy, because it follows the function's authentication mode
	if err := d.populateTrustedIssuerLabel(functionConfig, functionInstance); err != nil {
		return errors.Wrap(err, "Failed to populate trusted issuer label")
	}

	// set alias as "latest" for now
	functionInstance.Spec.Alias = common.FunctionTagLatest

	// there are two cases here:
	// 1. user specified --run-image: in this case, we will get here with a full URL in the image field (e.g.
	//    localhost:5000/foo:latest)
	// 2. user didn't specify --run-image and a build was performed. in such a case, image is set to the image
	//    name:tag (e.g. foo:latest) and we need to prepend run registry

	// if, for some reason, the run registry is specified, prepend that
	if functionConfig.Spec.RunRegistry != "" {

		// if image doesn't have a registry yet OR runRegistry is set explicitly (not the same as default),
		// enrich it with the run registry
		if !common.ImageHasRegistry(functionInstance.Spec.Image) {
			functionInstance.Spec.Image = fmt.Sprintf("%s/%s", functionConfig.Spec.RunRegistry, functionInstance.Spec.Image)
		} else if functionConfig.Spec.RunRegistry != d.defaultRunRegistryURL &&
			!strings.HasPrefix(functionInstance.Spec.Image, fmt.Sprintf("%s/", functionConfig.Spec.RunRegistry)) {
			functionInstance.Spec.Image = fmt.Sprintf("%s/%s", functionConfig.Spec.RunRegistry, functionInstance.Spec.Image)
		}
	}

	// update status
	functionInstance.Status = *functionStatus
	return nil

}

func (d *Deployer) getFunctionPodLogsAndEvents(ctx context.Context, namespace, name, containerName string) (string, string) {
	var briefErrorsMessage string
	podLogsMessage := "\nPod logs:\n"

	// list pods
	functionPods, listPodErr := d.consumer.KubeClientSet.ListPods(ctx, namespace, metav1.ListOptions{
		LabelSelector: common.CompileListFunctionPodsLabelSelector(name),
	})

	if listPodErr != nil {
		podLogsMessage += fmt.Sprintf("Failed to list pods: %s\n", listPodErr.Error())
		return podLogsMessage, ""
	}

	if len(functionPods.Items) == 0 {
		podLogsMessage += fmt.Sprintf("No pods found for %s:%s, is replicas set to 0?",
			namespace,
			name)

		return podLogsMessage, briefErrorsMessage

	}

	// extract logs from the last created pod
	pod := d.getLastCreatedPod(functionPods.Items)

	// get the pod logs
	podLogsMessage += "\n* " + pod.Name + "\n"

	maxLogLines := int64(MaxLogLines)
	options := &v1.PodLogOptions{TailLines: &maxLogLines, Container: containerName}
	if logsRequest, getLogsErr := d.consumer.KubeClientSet.StreamPodLogs(
		ctx,
		namespace,
		pod.Name,
		options); getLogsErr != nil {
		podLogsMessage += "Failed to read logs: " + getLogsErr.Error() + "\n"
	} else {
		scanner := bufio.NewScanner(logsRequest)

		var formattedProcessorLogs string

		// close the stream
		defer logsRequest.Close() // nolint: errcheck

		formattedProcessorLogs, briefErrorsMessage = d.platform.GetProcessorLogsAndBriefError(scanner)

		podLogsMessage += formattedProcessorLogs
	}

	podWarningEvents, err := d.getFunctionPodWarningEvents(ctx, namespace, pod.Name)
	if err != nil {
		podLogsMessage += "Failed to get pod warning events: " + err.Error() + "\n"
	} else if briefErrorsMessage == "" && podWarningEvents != "" {

		// if there is no brief error message and there are warning events - add them
		podLogsMessage += "\n* Warning events:\n" + podWarningEvents
		briefErrorsMessage += podWarningEvents
	}

	return podLogsMessage, briefErrorsMessage
}

func (d *Deployer) getFunctionPodWarningEvents(ctx context.Context, namespace string, podName string) (string, error) {
	eventList, err := d.consumer.KubeClientSet.ListEvents(ctx, namespace, metav1.ListOptions{})
	if err != nil {
		return "", err
	}

	var podWarningEvents []string
	for _, event := range eventList.Items {
		if event.InvolvedObject.Name == podName && event.Type == "Warning" {
			if !common.StringInSlice(event.Message, podWarningEvents) {
				podWarningEvents = append(podWarningEvents, event.Message)
			}
		}
	}

	if len(podWarningEvents) == 0 {
		return "", nil
	}

	return fmt.Sprintf("%s\n", strings.Join(podWarningEvents, "\n")), nil
}

func (d *Deployer) getLastCreatedPod(pods []v1.Pod) v1.Pod {
	var latestPod v1.Pod

	// get the latest pod
	for _, pod := range pods {
		if latestPod.CreationTimestamp.Before(&pod.CreationTimestamp) {
			latestPod = pod
		}
	}

	return latestPod
}

func waitForFunctionReadiness(ctx context.Context,
	consumer *Consumer,
	namespace string,
	name string) (*nuclioio.NuclioFunction, error) {
	var err error
	var function *nuclioio.NuclioFunction

	// gets the function, checks if ready
	conditionFunc := func(conditionCtx context.Context) (bool, error) {

		// get the appropriate function CR
		function, err = consumer.NuclioClientSet.GetNuclioFunction(conditionCtx, namespace, name)
		if err != nil {
			return true, err
		}

		switch function.Status.State {
		case functionconfig.FunctionStateScaledToZero:
			return true, nil
		case functionconfig.FunctionStateReady:
			return true, nil
		case functionconfig.FunctionStateError, functionconfig.FunctionStateUnhealthy:
			return false, errors.Errorf("NuclioFunction in %s state:\n%s",
				function.Status.State,
				function.Status.Message)
		default:

			// keep waiting
			return false, nil
		}
	}

	return function, wait.PollUntilContextCancel(ctx, 250*time.Millisecond, true, conditionFunc)
}

// populateTrustedIssuerLabel sets the trusted issuer label on the function from its authentication mode, replacing any
// stored or user-supplied value. Unlike the other labels it can change after creation.
func (d *Deployer) populateTrustedIssuerLabel(functionConfig *functionconfig.Config,
	functionInstance *nuclioio.NuclioFunction) error {

	delete(functionInstance.Labels, common.NuclioResourceLabelKeyTrustedIssuer)

	platformConfig := d.platform.GetConfig()
	if !platformConfig.IsFunctionAuthenticationEnabled() {
		return nil
	}

	httpTrigger, err := functionconfig.GetHTTPTrigger(functionConfig.Spec.Triggers)
	if err != nil {
		// trusted issuers is only relevant to external authentication mode, which requires exactly one http trigger
		return nil
	}

	authConfig, err := auth.FunctionAuthConfigFromAttributes(httpTrigger.Attributes,
		auth.AuthenticationModeExternal)
	if err != nil {
		return errors.Wrap(nuclio.WrapErrBadRequest(err), "Failed to resolve function authentication")
	}

	// if the function is not in external mode, no label is needed
	if authConfig.Mode != auth.AuthenticationModeExternal {
		return nil
	}

	if functionInstance.Labels == nil {
		functionInstance.Labels = map[string]string{}
	}
	functionInstance.Labels[common.NuclioResourceLabelKeyTrustedIssuer] = authConfig.ExternalIssuer
	return nil
}
