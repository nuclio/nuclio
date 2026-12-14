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

package platformconfig

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/containerimagebuilderpusher"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/opa"
	"github.com/nuclio/nuclio/pkg/platform/kube/utils"
	"github.com/nuclio/nuclio/pkg/processor/build/runtimeconfig"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	opaclient "github.com/nuclio/opa-client"
	"github.com/v3io/scaler/pkg/scalertypes"
	autosv2 "k8s.io/api/autoscaling/v2"
	v1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Config struct {
	Kind                      string                           `json:"kind,omitempty"`
	WebAdmin                  WebServer                        `json:"webAdmin,omitempty"`
	HealthCheck               WebServer                        `json:"healthCheck,omitempty"`
	Logger                    Logger                           `json:"logger,omitempty"`
	Metrics                   Metrics                          `json:"metrics,omitempty"`
	ScaleToZero               ScaleToZero                      `json:"scaleToZero,omitempty"`
	AutoScale                 AutoScale                        `json:"autoScale,omitempty"`
	SupportedAutoScaleMetrics []functionconfig.AutoScaleMetric `json:"supportedAutoScaleMetrics,omitempty"`
	AutoScaleMetricsMode      AutoScaleMetricsMode             `json:"autoScaleMetricsMode,omitempty"`
	CronTriggerCreationMode   CronTriggerCreationMode          `json:"cronTriggerCreationMode,omitempty"`
	FunctionAugmentedConfigs  []LabelSelectorAndConfig         `json:"functionAugmentedConfigs,omitempty"`
	FunctionReadinessTimeout  *string                          `json:"functionReadinessTimeout,omitempty"`
	FunctionInvocationTimeout *string                          `json:"functionInvocationTimeout,omitempty"`
	IngressConfig             IngressConfig                    `json:"ingressConfig,omitempty"`
	Kube                      PlatformKubeConfig               `json:"kube,omitempty"`
	Local                     PlatformLocalConfig              `json:"local,omitempty"`
	RuntimeBaseImages         map[string]string                `json:"runtimeBaseImages,omitempty"`
	ImageRegistryOverrides    ImageRegistryOverridesConfig     `json:"imageRegistryOverrides,omitempty"`
	Runtime                   *runtimeconfig.Config            `json:"runtime,omitempty"`
	ProjectsLeader            *ProjectsLeader                  `json:"projectsLeader,omitempty"`
	ManagedNamespaces         []string                         `json:"managedNamespaces,omitempty"`
	IguazioSessionCookie      string                           `json:"iguazioSessionCookie,omitempty"`
	Opa                       *opa.Config                      `json:"opa,omitempty"`
	StreamMonitoring          StreamMonitoringConfig           `json:"streamMonitoring,omitempty"`
	SensitiveFields           SensitiveFieldsConfig            `json:"sensitiveFields,omitempty"`
	DisableDefaultHTTPTrigger bool                             `json:"disableDefaultHTTPTrigger,omitempty"`
	ServiceAccountConfig      ServiceAccountConfig             `json:"serviceAccount,omitempty"`
	Authentication            *Authentication                  `json:"authentication,omitempty"`

	ContainerBuilderConfiguration *containerimagebuilderpusher.ContainerBuilderConfiguration `json:"containerBuilderConfiguration,omitempty"`

	// stores the encoded FunctionReadinessTimeout as time.Duration
	functionReadinessTimeout *time.Duration

	// stores the encoded FunctionInvocationTimeout as time.Duration
	functionInvocationTimeout *time.Duration

	// stores the encoded ScaleToZero.ReadinessPollInterval as time.Duration
	scaleToZeroReadinessPollInterval *time.Duration
}

// configAlias has Config's exact fields/tags but none of its methods, so marshaling it
// from within MarshalJSON below can't recurse.
type configAlias Config

// MarshalJSON redacts IguazioSessionCookie, a live, replayable session token, so it
// never reaches a log sink or other JSON output.
func (c Config) MarshalJSON() ([]byte, error) {
	if c.IguazioSessionCookie != "" {
		c.IguazioSessionCookie = redactedSecretValue
	}
	return json.Marshal(configAlias(c))
}

// String redacts the same way as MarshalJSON, so fmt's %v/%+v/%s - which format via
// reflection and don't call json.Marshaler - can't be used to bypass the redaction.
func (c Config) String() string {
	encoded, err := c.MarshalJSON()
	if err != nil {
		return redactedSecretValue
	}
	return string(encoded)
}

func NewPlatformConfig(configurationPath string) (*Config, error) {

	// read or get default platform config
	platformConfigurationReader, err := NewReader()
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create platform configuration reader")
	}

	config, err := platformConfigurationReader.ReadFileOrDefault(configurationPath)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read platform configuration")
	}

	// determine config kind
	if len(os.Getenv("KUBERNETES_SERVICE_HOST")) != 0 && len(os.Getenv("KUBERNETES_SERVICE_PORT")) != 0 {
		config.Kind = common.KubePlatformName
	} else {
		config.Kind = common.LocalPlatformName
	}

	if err := config.EnrichPlatformConfig(); err != nil {
		return nil, errors.Wrap(err, "Failed to enrich platform configurations")
	}

	if err = config.ValidatePlatformConfig(); err != nil {
		return nil, errors.Wrap(err, "Failed to validate platform configuration")
	}

	return config, nil
}

func (c *Config) EnrichPlatformConfig() error {
	defaultPlatformConfiguration := GetDefaultPlatformConfiguration()

	// enrich opa configuration
	c.enrichOpaConfig()

	// enrich local platform configuration
	c.enrichLocalPlatform()

	if c.Logger.Sinks == nil {
		c.Logger.Sinks = defaultPlatformConfiguration.Logger.Sinks
	}
	if c.Logger.Functions == nil {
		c.Logger.Functions = defaultPlatformConfiguration.Logger.Functions
	}
	if c.Logger.System == nil {
		c.Logger.System = defaultPlatformConfiguration.Logger.System
	}

	// resolve cron trigger creation mode according to platform
	if c.CronTriggerCreationMode == "" {
		switch c.Kind {
		case common.KubePlatformName:
			c.CronTriggerCreationMode = KubeCronTriggerCreationMode
		default:
			c.CronTriggerCreationMode = ProcessorCronTriggerCreationMode
		}
	}

	if c.Kube.DefaultServiceType == "" {
		c.Kube.DefaultServiceType = DefaultServiceType
	}

	if c.Kube.PreemptibleNodes != nil {
		if c.Kube.PreemptibleNodes.DefaultMode == "" {
			c.Kube.PreemptibleNodes.DefaultMode = functionconfig.RunOnPreemptibleNodesPrevent
		}
	}

	if c.FunctionReadinessTimeout == nil {
		encodedReadinessTimeoutDuration := (DefaultFunctionReadinessTimeoutSeconds * time.Second).String()
		c.FunctionReadinessTimeout = &encodedReadinessTimeoutDuration
	}

	if c.FunctionInvocationTimeout == nil {
		encodedInvocationTimeoutDuration := (DefaultFunctionInvocationTimeoutSeconds * time.Second).String()
		c.FunctionInvocationTimeout = &encodedInvocationTimeoutDuration
	}

	if c.ScaleToZero.MultiTargetStrategy == "" {
		c.ScaleToZero.MultiTargetStrategy = scalertypes.MultiTargetStrategyRandom
	}

	// default to custom metrics client for backwards compatibility because it was the only option before
	if c.ScaleToZero.MetricsClient.Kind == "" {
		c.ScaleToZero.MetricsClient.Kind = scalertypes.KindK8sMetricsClient
	}

	if c.ScaleToZero.ReadinessPollInterval == "" {
		c.ScaleToZero.ReadinessPollInterval = DefaultReadinessPollInterval.String()
	}

	// fall back to legacy default
	if !AutoScaleMetricsModeIsValid(c.AutoScaleMetricsMode) {
		c.AutoScaleMetricsMode = AutoScaleMetricsModeLegacy
	}

	if c.StreamMonitoring.WebapiURL == "" {
		c.StreamMonitoring.WebapiURL = DefaultStreamMonitoringWebapiURL
	}

	if c.StreamMonitoring.V3ioRequestConcurrency == 0 {
		c.StreamMonitoring.V3ioRequestConcurrency = DefaultV3ioRequestConcurrency
	}

	if c.Kube.DefaultHTTPIngressClassName == "" {
		c.Kube.DefaultHTTPIngressClassName = DefaultHTTPIngressClassName
	}

	functionReadinessTimeout, err := time.ParseDuration(*c.FunctionReadinessTimeout)
	if err != nil {
		return errors.Wrap(err, "Failed to parse function readiness timeout")
	}
	c.functionReadinessTimeout = &functionReadinessTimeout

	functionInvocationTimeout, err := time.ParseDuration(*c.FunctionInvocationTimeout)
	if err != nil {
		return errors.Wrap(err, "Failed to parse function invocation timeout")
	}
	c.functionInvocationTimeout = &functionInvocationTimeout

	scaleToZeroReadinessPollInterval, err := time.ParseDuration(c.ScaleToZero.ReadinessPollInterval)
	if err != nil {
		return errors.Wrap(err, "Failed to parse scale to zero readiness poll interval")
	}
	c.scaleToZeroReadinessPollInterval = &scaleToZeroReadinessPollInterval

	c.SensitiveFields.CompileSensitiveFieldsRegex()

	utils.EnrichProbe(&c.Kube.DefaultReadinessProbe, defaultPlatformConfiguration.Kube.DefaultReadinessProbe)
	utils.EnrichProbe(&c.Kube.DefaultLivenessProbe, defaultPlatformConfiguration.Kube.DefaultLivenessProbe)
	c.enrichElasticSearchConfig()
	c.enrichRuntimeBaseImages()
	if err := c.enrichAndValidateProjectsLeaderConfig(); err != nil {
		return errors.Wrap(err, "Failed to enrich projects leader configuration")
	}
	c.enrichAuthentication()

	return nil
}

func (c *Config) GetSystemLoggerSinks() (map[string]LoggerSinkWithLevel, error) {
	return c.getLoggerSinksWithLevel(c.Logger.System)
}

func (c *Config) GetFunctionLoggerSinks(functionConfig *functionconfig.Config) (map[string]LoggerSinkWithLevel, error) {
	var loggerSinkBindings []LoggerSinkBinding
	switch {

	// if user specified only one logger sink and did not specify its name, this is the way to specify the level
	// and use platform configuration
	case len(functionConfig.Spec.LoggerSinks) == 1 && functionConfig.Spec.LoggerSinks[0].Sink == "":
		for _, loggerSinkBinding := range c.Logger.Functions {
			loggerSinkBindings = append(loggerSinkBindings, LoggerSinkBinding{
				Sink:  loggerSinkBinding.Sink,
				Level: functionConfig.Spec.LoggerSinks[0].Level,
			})
		}

	// if the function specifies logger sinks, use that. otherwise use the default platform-specified logger sinks
	case len(functionConfig.Spec.LoggerSinks) > 0:
		for _, loggerSink := range functionConfig.Spec.LoggerSinks {
			loggerSinkBindings = append(loggerSinkBindings, LoggerSinkBinding{
				Level: loggerSink.Level,
				Sink:  loggerSink.Sink,
			})
		}
	default:
		loggerSinkBindings = c.Logger.Functions
	}

	return c.getLoggerSinksWithLevel(loggerSinkBindings)
}

func (c *Config) GetDefaultFunctionReadinessTimeout() time.Duration {

	// provided by the platform-c
	if c.functionReadinessTimeout != nil {
		return *c.functionReadinessTimeout
	}

	// no configuration were explicitly given, return default
	return DefaultFunctionReadinessTimeoutSeconds * time.Second
}

func (c *Config) GetDefaultFunctionInvocationTimeout() time.Duration {

	// provided by the platform-c
	if c.functionInvocationTimeout != nil {
		return *c.functionInvocationTimeout
	}

	// no configuration were explicitly given, return default
	return DefaultFunctionInvocationTimeoutSeconds * time.Second
}

func (c *Config) GetScaleToZeroReadinessPollInterval() time.Duration {

	// provided by the platform config
	if c.scaleToZeroReadinessPollInterval != nil {
		return *c.scaleToZeroReadinessPollInterval
	}

	// no configuration was explicitly given, return default
	return DefaultReadinessPollInterval
}

func (c *Config) GetFunctionReadinessTimeoutOrDefault(functionReadinessTimeoutSeconds int) int {
	if functionReadinessTimeoutSeconds == 0 {
		return int(c.GetDefaultFunctionReadinessTimeout().Seconds())
	}
	return functionReadinessTimeoutSeconds
}

func (c *Config) GetSystemMetricSinks() (map[string]MetricSink, error) {
	return c.getMetricSinks(c.Metrics.System)
}

func (c *Config) GetFunctionMetricSinks() (map[string]MetricSink, error) {
	return c.getMetricSinks(c.Metrics.Functions)
}

func (c *Config) GetDefaultSupportedAutoScaleMetrics() []functionconfig.AutoScaleMetric {
	return []functionconfig.AutoScaleMetric{

		// Resource metrics
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: string(v1.ResourceCPU),
			},
			SourceType:  autosv2.ResourceMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypePercentage,
		},
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: string(v1.ResourceMemory),
			},
			SourceType:  autosv2.ResourceMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypePercentage,
		},
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: "gpu",
			},
			SourceType:  autosv2.PodsMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypePercentage,
		},

		// Stream metrics
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: "nuclio_processor_stream_high_water_mark_processed_lag",
			},
			SourceType:  autosv2.ExternalMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypeInt,
		},
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: "nuclio_processor_stream_high_water_mark_committed_lag",
			},
			SourceType:  autosv2.ExternalMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypeInt,
		},

		// Event metrics
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: "nuclio_processor_worker_pending_allocation_current",
			},
			SourceType:  autosv2.ExternalMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypeInt,
		},
		{
			ScaleResource: functionconfig.ScaleResource{
				MetricName: "nuclio_processor_worker_allocation_wait_duration_ms_sum",
			},
			SourceType:  autosv2.ExternalMetricSourceType,
			DisplayType: functionconfig.AutoScaleMetricTypeInt,
		},
	}
}

func (c *Config) GetDefaultWindowSizePresets() []string {
	return []string{
		"1m",
		"2m",
		"5m",
		"10m",
		"30m",
	}
}

// EnrichFunctionContainerResources enriches the function container's requests and limits with the default
// resources defined in the platform config, only if they are not already configured
func (c *Config) EnrichFunctionContainerResources(ctx context.Context,
	logger logger.Logger,
	resources *v1.ResourceRequirements) {
	c.enrichContainerResources(ctx,
		logger,
		resources,
		c.Kube.DefaultFunctionPodResources,
		true)
}

// EnrichSupplementaryContainerResources enriches the sidecar/init container's requests and limits with the default
// resources defined in the platform config, only if they are not already configured
func (c *Config) EnrichSupplementaryContainerResources(ctx context.Context,
	logger logger.Logger,
	resources *v1.ResourceRequirements) {
	c.enrichContainerResources(ctx,
		logger,
		resources,
		c.Kube.DefaultSidecarResources,
		false)
}

func (c *Config) EnableSensitiveFieldMasking() {
	c.SensitiveFields.MaskSensitiveFields = true
}

func (c *Config) DisableSensitiveFieldMasking() {
	c.SensitiveFields.MaskSensitiveFields = false
}

func (c *Config) ValidatePlatformConfig() error {
	if err := c.validateRuntimeBaseImages(); err != nil {
		return errors.Wrap(err, "Failed to validate runtime base images")
	}

	if c.scaleToZeroReadinessPollInterval != nil && *c.scaleToZeroReadinessPollInterval <= 0 {
		return errors.Errorf("Scale to zero readiness poll interval must be positive, got %s",
			*c.scaleToZeroReadinessPollInterval)
	}

	if err := c.Kube.ElasticSearchConfig.Validate(); err != nil {
		return errors.Wrap(err, "Failed to validate Elasticsearch config")
	}

	if err := c.validateAuthentication(); err != nil {
		return errors.Wrap(err, "Failed to validate authentication config")
	}

	if err := c.validateDefaultCronTriggerServiceAccount(); err != nil {
		return errors.Wrap(err, "Failed to validate default cron trigger service account")
	}

	if err := c.validateDefaultFunctionPodLabels(); err != nil {
		return errors.Wrap(err, "Failed to validate default function pod labels")
	}

	return nil
}

// validateDefaultFunctionPodLabels validates the default function pod labels are valid kubernetes labels,
// and that none of them uses a key reserved for nuclio
func (c *Config) validateDefaultFunctionPodLabels() error {
	if err := utils.ValidateLabels(c.Kube.DefaultFunctionPodLabels); err != nil {
		return errors.Wrap(err, "Invalid default function pod labels")
	}

	for labelKey := range c.Kube.DefaultFunctionPodLabels {
		if strings.HasPrefix(labelKey, common.NuclioLabelKeyPrefix) {
			return errors.Errorf("Default function pod label key %s uses the reserved prefix %s",
				labelKey,
				common.NuclioLabelKeyPrefix)
		}
	}

	return nil
}

// validateDefaultCronTriggerServiceAccount validates the default cron trigger service account.
func (c *Config) validateDefaultCronTriggerServiceAccount() error {
	if !c.IsFunctionAuthenticationEnabled() {
		return nil
	}

	// an unset default is reported per deployment, so it does not fail the startup of an upgraded platform
	serviceAccount := strings.TrimSpace(c.Kube.DefaultCronTriggerServiceAccount)
	if serviceAccount == "" {
		return nil
	}

	if errs := validation.IsDNS1123Subdomain(serviceAccount); len(errs) > 0 {
		return errors.Errorf("Default cron trigger service account is invalid: %s. Service account: %s",
			strings.Join(errs, "; "),
			serviceAccount)
	}

	for _, forbiddenServiceAccount := range c.Kube.DefaultForbiddenServiceAccounts {
		if strings.EqualFold(strings.TrimSpace(forbiddenServiceAccount), serviceAccount) {
			return errors.Errorf("Default cron trigger service account is forbidden: %s", serviceAccount)
		}
	}

	return nil
}

func (c *Config) validateAuthentication() error {
	if !c.IsFunctionAuthenticationEnabled() {
		return nil
	}

	if c.Authentication == nil {
		return errors.New("Authentication config is nil after enrichment")
	}

	// without an image, the platform would inject a sidecar container k8s rejects the deployment for
	if c.Authentication.AuthSidecarImage == "" {
		return errors.New("AuthSidecarImage must be set when functionAuthenticationEnabled is true")
	}

	if c.Authentication.AuthURL == "" {
		return errors.New("AuthURL must be set when functionAuthenticationEnabled is true")
	}

	if _, err := url.Parse(c.Authentication.AuthURL); err != nil {
		return errors.Wrapf(err, "Invalid AuthURL: %s", c.Authentication.AuthURL)
	}

	if c.Authentication.SignInURL == "" {
		return errors.New("SignInURL must be set when functionAuthenticationEnabled is true")
	}

	if _, err := url.Parse(c.Authentication.SignInURL); err != nil {
		return errors.Wrapf(err, "Invalid SignInURL: %s", c.Authentication.SignInURL)
	}

	// basicAuth cannot be the platform-wide default: it requires per-function credentials
	// (username + password) that cannot be supplied at the platform config level.
	if c.Authentication.DefaultMode == auth.AuthenticationModeBasicAuth {
		return errors.New("Default authentication mode cannot be 'basicAuth': basicAuth requires per-function credentials")
	}

	// external cannot be the platform-wide default either: it requires a per-function issuer.
	if c.Authentication.DefaultMode == auth.AuthenticationModeExternal {
		return errors.New("Default authentication mode cannot be 'external': external requires a per-function issuer")
	}
	mode := string(c.Authentication.DefaultMode)
	authModes := c.Authentication.GetAllowedFunctionAuthenticationModes()
	for _, valid := range authModes {
		if mode == valid {
			return nil
		}
	}
	return errors.Errorf("Invalid default authentication mode, must be one of %s: %s",
		strings.Join(authModes, ", "), mode)
}

func (c *Config) validateRuntimeBaseImages() error {
	if c.RuntimeBaseImages == nil {
		return errors.New("No runtime base images specified")
	}

	// validate that specific python versions are used
	if _, genericPythonExists := c.RuntimeBaseImages[common.RuntimePython]; genericPythonExists {
		return errors.New("Python runtime base image keys must specify a version (e.g. `python:3.11`)")
	}

	// validate there is no empty base image value
	for runtimeName, baseImage := range c.RuntimeBaseImages {
		if baseImage == "" {
			return errors.Errorf("Runtime has an empty base image value. Runtime: %s", runtimeName)
		}
	}

	return nil
}

// enrichContainerResources enriches an object's requests and limits with the default
// resources defined in the platform config, only if they are not already configured
func (c *Config) enrichContainerResources(ctx context.Context,
	logger logger.Logger,
	resources *v1.ResourceRequirements,
	defaultContainerResources PodResourceRequirements,
	enrichLimits bool) {

	logger.DebugWithCtx(ctx,
		"Populating resources with default values",
		"defaultContainerResources", defaultContainerResources)

	if resources.Requests == nil {
		resources.Requests = make(v1.ResourceList)
	}

	if cpuRequest, exists := resources.Requests["cpu"]; !exists || cpuRequest.IsZero() {
		resources.Requests["cpu"] = common.ParseQuantityOrDefault(defaultContainerResources.Requests.CPU,
			"25m",
			logger)
	}
	if memoryRequest, exists := resources.Requests["memory"]; !exists || memoryRequest.IsZero() {
		resources.Requests["memory"] = common.ParseQuantityOrDefault(defaultContainerResources.Requests.Memory,
			"1Mi",
			logger)
	}

	// only set limits if this is not a sidecar
	if enrichLimits {
		if resources.Limits == nil {
			resources.Limits = make(v1.ResourceList)
		}
		if cpuLimit, exists := resources.Limits["cpu"]; !exists || cpuLimit.IsZero() {
			cpuQuantity, err := apiresource.ParseQuantity(defaultContainerResources.Limits.CPU)
			if err == nil {
				resources.Limits["cpu"] = cpuQuantity
			}
		}
		if memoryLimit, exists := resources.Limits["memory"]; !exists || memoryLimit.IsZero() {
			memoryQuantity, err := apiresource.ParseQuantity(defaultContainerResources.Limits.Memory)
			if err == nil {
				resources.Limits["memory"] = memoryQuantity
			}
		}
	}

	logger.DebugWithCtx(ctx,
		"Populated resources with default values",
		"resources", resources.String())
}

func (c *Config) getMetricSinks(metricSinkNames []string) (map[string]MetricSink, error) {
	metricSinks := map[string]MetricSink{}

	for _, metricSinkName := range metricSinkNames {
		metricSink, metricSinkFound := c.Metrics.Sinks[metricSinkName]
		if !metricSinkFound {
			return nil, errors.Errorf("Failed to find metric sink %s", metricSinkName)
		}

		metricSinks[metricSinkName] = metricSink
	}

	return metricSinks, nil
}

func (c *Config) getLoggerSinksWithLevel(loggerSinkBindings []LoggerSinkBinding) (map[string]LoggerSinkWithLevel, error) {
	LoggerSinksWithLevel := map[string]LoggerSinkWithLevel{}

	// iterate over system bindings, look for logger sink by name
	for _, sinkBinding := range loggerSinkBindings {

		// get sink by name
		sink, sinkFound := c.Logger.Sinks[sinkBinding.Sink]
		if !sinkFound {
			return nil, errors.Errorf("Failed to find logger sink %s", sinkBinding.Sink)
		}

		LoggerSinksWithLevel[sinkBinding.Sink] = LoggerSinkWithLevel{
			Level:    sinkBinding.Level,
			Sink:     sink,
			redactor: common.GetRedactorInstance(nil),
		}
	}

	return LoggerSinksWithLevel, nil
}

func (c *Config) enrichAndValidateProjectsLeaderConfig() error {
	if c.ProjectsLeader == nil {
		return nil
	}

	// ProjectSync2PCEnabled is opt-in; default to false so existing deployments that
	// have not yet upgraded MLRun to 2PC support are unaffected.
	if !c.ProjectsLeader.ProjectSync2PCEnabled {
		c.ProjectsLeader.ProjectSync2PCEnabled = DefaultProjectSync2PCEnabled
	}

	// Oris leader-origin calls are verified against Leader Identity (see ProjectsLeader.TrustsLeaderOrigin);
	// an unset Identity would make every leader-origin call fail closed with no clear cause.
	if c.ProjectsLeader.Kind == ProjectsLeaderKindOris && c.ProjectsLeader.Identity == "" {
		return errors.New("projectsLeader.Identity is required when projectsLeader.kind is \"oris\"")
	}

	return nil
}

func (c *Config) enrichLocalPlatform() {

	// if set via envvar, override given configuration
	c.Local.FunctionContainersHealthinessEnabled = common.GetEnvOrDefaultBool(
		"NUCLIO_CHECK_FUNCTION_CONTAINERS_HEALTHINESS", true)

	if c.Local.FunctionContainersHealthinessInterval == 0 {
		c.Local.FunctionContainersHealthinessInterval = time.Second * 30
	}

	if c.Local.FunctionContainersHealthinessTimeout == 0 {
		c.Local.FunctionContainersHealthinessTimeout = time.Second * 5
	}

	if c.Local.FunctionContainersGracefulTerminationTimeout == 0 {
		c.Local.FunctionContainersGracefulTerminationTimeout = time.Second * 10
	}
}

// IsFunctionAuthenticationEnabled reports whether the platform-wide function-level authentication
// feature flag is enabled (gates injecting the auth-proxy sidecar in front of function pods).
func (c *Config) IsFunctionAuthenticationEnabled() bool {
	if c.Authentication == nil {
		return false
	}
	return c.Authentication.FunctionAuthenticationEnabled
}

func (c *Config) enrichAuthentication() {
	if c.Authentication == nil {
		c.Authentication = &Authentication{}
	}
	if c.Authentication.AuthKind == "" {
		c.Authentication.AuthKind = c.Opa.AuthKind
	}
	if c.Authentication.DefaultMode == "" {
		c.Authentication.DefaultMode = auth.AuthenticationModeNone
	}
}

func (c *Config) enrichOpaConfig() {
	if c.Opa == nil {
		c.Opa = &opa.Config{
			Config: &opaclient.Config{},
		}
	}

	if c.Opa.Address == "" {
		c.Opa.Address = "127.0.0.1:8181"
	}

	if c.Opa.ClientKind == "" {
		c.Opa.ClientKind = opaclient.ClientKindNop
		c.Opa.AuthKind = auth.KindNop
	}

	if c.Opa.RequestTimeout == 0 {
		c.Opa.RequestTimeout = opa.DefaultRequestTimeout
	}

	if c.Opa.PermissionQueryPath == "" {
		c.Opa.PermissionQueryPath = opa.DefaultPermissionQueryPath
	}

	if c.Opa.PermissionFilterPath == "" {
		c.Opa.PermissionFilterPath = opa.DefaultPermissionFilterPath
	}
}

func (c *Config) enrichElasticSearchConfig() {
	if c.Kube.ElasticSearchConfig == nil {
		return
	}

	// override with environment variable if set
	if envPassword := os.Getenv("NUCLIO_ELASTIC_SEARCH_PASSWORD"); envPassword != "" {
		c.Kube.ElasticSearchConfig.Password = envPassword
	}
	if envAPIKey := os.Getenv("NUCLIO_ELASTIC_SEARCH_API_KEY"); envAPIKey != "" {
		c.Kube.ElasticSearchConfig.APIKey = envAPIKey
	}
}

func (c *ElasticSearchConfig) Validate() error {
	if c == nil {
		return nil
	}
	passwordConfigured := c.Password != "" || common.GetEnvOrDefaultString("NUCLIO_ELASTIC_SEARCH_PASSWORD", "") != ""
	apiKeyConfigured := c.APIKey != "" || common.GetEnvOrDefaultString("NUCLIO_ELASTIC_SEARCH_API_KEY", "") != ""
	if passwordConfigured && apiKeyConfigured {
		return errors.New("Elasticsearch authentication misconfiguration: basic auth (password) and API key auth are mutually exclusive — please configure only one")
	}
	return nil
}

// getDefaultRuntimeBaseImages returns the default runtime base images
func (c *Config) getDefaultRuntimeBaseImages() map[string]string {
	return map[string]string{
		common.RuntimeShell:      "alpine:3.23",
		common.RuntimeGolang:     "alpine:3.23",
		common.RuntimePython310:  "python:3.10",
		common.RuntimePython311:  "python:3.11",
		common.RuntimePython312:  "python:3.12",
		common.RuntimeNodejs:     "node:20",
		common.RuntimeJava:       "docker.io/library/eclipse-temurin:25-jre-noble",
		common.RuntimeRuby:       "ruby:2.4.4-alpine",
		common.RuntimeDotnetcore: "mcr.microsoft.com/dotnet/runtime:9.0",
	}
}

func (c *Config) enrichRuntimeBaseImages() {
	if c.RuntimeBaseImages == nil {
		c.RuntimeBaseImages = c.getDefaultRuntimeBaseImages()
		return
	}

	// fill in any missing runtime base images with defaults and runtimes with an empty base image value
	for runtimeName, defaultBaseImage := range c.getDefaultRuntimeBaseImages() {
		if _, exists := c.RuntimeBaseImages[runtimeName]; !exists {
			c.RuntimeBaseImages[runtimeName] = defaultBaseImage
		}
	}
}

func GetDefaultPlatformConfiguration() *Config {
	trueValue := true
	defaultSinkName := "stdout"

	return &Config{
		WebAdmin: WebServer{
			Enabled:       &trueValue,
			ListenAddress: ":8081",
		},
		HealthCheck: WebServer{
			Enabled:       &trueValue,
			ListenAddress: ":8082",
		},
		Logger: Logger{

			// create an STDOUT sink and bind everything to it @ debug level
			Sinks: map[string]LoggerSink{
				defaultSinkName: {Kind: LoggerSinkKindStdout},
			},

			System: []LoggerSinkBinding{
				{Level: "debug", Sink: defaultSinkName},
			},

			Functions: []LoggerSinkBinding{
				{Level: "debug", Sink: defaultSinkName},
			},
		},
		Kube: PlatformKubeConfig{
			DefaultReadinessProbe: DefaultReadinessProbeConfiguration,
			DefaultLivenessProbe:  DefaultLivenessProbeConfiguration,
		},
	}
}
