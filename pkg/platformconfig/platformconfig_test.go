//go:build test_unit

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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/iguazio"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/opa"
	"github.com/nuclio/nuclio/pkg/processor/build/runtimeconfig"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	opaclient "github.com/nuclio/opa-client"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1"
)

type PlatformConfigTestSuite struct {
	suite.Suite
	logger logger.Logger
	reader *Reader
	ctx    context.Context
}

func (suite *PlatformConfigTestSuite) SetupTest() {
	suite.logger, _ = nucliozap.NewNuclioZapTest("test")
	suite.reader, _ = NewReader()
	suite.ctx = context.Background()
}

func (suite *PlatformConfigTestSuite) TestReadConfiguration() {
	configurationContents := `
functionReadinessTimeout: 10s
webAdmin:
  enabled: true
  listenAddress: :8081
kube:
  defaultFunctionTolerations:
  - key: somekey
    value: somevalue
    effect: NoSchedule
  defaultFunctionNodeSelector:
    defaultFunctionNodeSelectorKey: defaultFunctionNodeSelectorValue
  defaultFunctionPodLabels:
    azure.workload.identity/use: "true"
runtime:
  common:
    env:
      someEnvKey: someEnvValue
  python:
    pipCAPath: /somewhere
    env:
      somePythonEnvKey: somePythonEnvValue
    buildArgs:
      a: b
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
      attributes:
        dontCrash: true
  system:
  - level: debug
    sink: prod-es
  - level: info
    sink: stdout
  functions:
  - level: info
    sink: stdout
metrics:
  sinks:
    mypush:
      kind: prometheusPush
      url: 10.0.0.1:30
      attributes:
        interval: "10s"
  system:
  - mypush
  functions:
  - mypush
`

	var readConfiguration, expectedConfiguration Config

	// init expected
	trueValue := true
	expectedConfiguration.WebAdmin.Enabled = &trueValue
	expectedConfiguration.WebAdmin.ListenAddress = ":8081"

	tenSecondsStr := "10s"
	expectedConfiguration.FunctionReadinessTimeout = &tenSecondsStr

	// logger
	expectedConfiguration.Logger.System = append(expectedConfiguration.Logger.System, LoggerSinkBinding{
		Level: "debug",
		Sink:  "prod-es",
	})

	expectedConfiguration.Logger.System = append(expectedConfiguration.Logger.System, LoggerSinkBinding{
		Level: "info",
		Sink:  "stdout",
	})

	expectedConfiguration.Logger.Functions = append(expectedConfiguration.Logger.Functions, LoggerSinkBinding{
		Level: "info",
		Sink:  "stdout",
	})

	// logger sinks
	expectedConfiguration.Logger.Sinks = map[string]LoggerSink{}

	expectedConfiguration.Logger.Sinks["stdout"] = LoggerSink{
		Kind: "stdout",
	}

	expectedConfiguration.Logger.Sinks["staging-es"] = LoggerSink{
		Kind: "elasticsearch",
		URL:  "http://10.0.0.1:9200",
	}

	expectedConfiguration.Logger.Sinks["prod-es"] = LoggerSink{
		Kind: "elasticsearch",
		URL:  "http://20.0.1:9200",
		Attributes: map[string]interface{}{
			"dontCrash": true,
		},
	}

	expectedConfiguration.Kube.DefaultFunctionNodeSelector = map[string]string{
		"defaultFunctionNodeSelectorKey": "defaultFunctionNodeSelectorValue",
	}

	expectedConfiguration.Kube.DefaultFunctionPodLabels = map[string]string{
		"azure.workload.identity/use": "true",
	}

	expectedConfiguration.Kube.DefaultFunctionTolerations = []corev1.Toleration{
		{
			Key:    "somekey",
			Value:  "somevalue",
			Effect: corev1.TaintEffectNoSchedule,
		},
	}

	// metric
	expectedConfiguration.Metrics.System = []string{"mypush"}
	expectedConfiguration.Metrics.Functions = []string{"mypush"}

	// metric sinks
	expectedConfiguration.Metrics.Sinks = map[string]MetricSink{}

	expectedConfiguration.Metrics.Sinks["mypush"] = MetricSink{
		Kind: "prometheusPush",
		URL:  "10.0.0.1:30",
		Attributes: map[string]interface{}{
			"interval": "10s",
		},
	}

	// runtime
	expectedConfiguration.Runtime = &runtimeconfig.Config{
		Common: &runtimeconfig.Common{
			Env: map[string]string{
				"someEnvKey": "someEnvValue",
			},
		},
		Python: &runtimeconfig.Python{
			Common: runtimeconfig.Common{
				Env: map[string]string{
					"somePythonEnvKey": "somePythonEnvValue",
				},
				BuildArgs: map[string]string{
					"a": "b",
				},
			},
			PipCAPath: "/somewhere",
		},
	}

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	suite.Require().Empty(cmp.Diff(&expectedConfiguration,
		&readConfiguration,
		cmpopts.IgnoreUnexported(Config{}),
		cmpopts.IgnoreUnexported(runtimeconfig.Python{})))
}

func (suite *PlatformConfigTestSuite) TestGetSystemLoggerSinks() {
	configurationContents := `
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
  system:
  - level: debug
    sink: prod-es
  - level: info
    sink: stdout
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	systemLoggerSinks, err := readConfiguration.GetSystemLoggerSinks()
	suite.Require().NoError(err)

	expectedSystemLoggerSinks := map[string]LoggerSinkWithLevel{
		"prod-es": {
			Level: "debug",
			Sink: LoggerSink{
				Kind: LoggerSinkKindElasticsearch,
				URL:  "http://20.0.1:9200",
			},
		},
		"stdout": {
			Level: "info",
			Sink: LoggerSink{
				Kind: LoggerSinkKindStdout,
			},
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedSystemLoggerSinks, &systemLoggerSinks, cmpopts.IgnoreUnexported(LoggerSinkWithLevel{})))
}

func (suite *PlatformConfigTestSuite) TestGetSystemLoggerSinksInvalidSink() {
	configurationContents := `
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
  system:
  - level: debug
    sink: blah
  - level: info
    sink: stdout
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	_, err = readConfiguration.GetSystemLoggerSinks()
	suite.Require().Error(err)
}

func (suite *PlatformConfigTestSuite) TestGetFunctionLoggerSinksNoFunctionConfig() {
	configurationContents := `
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
  functions:
  - level: info
    sink: stdout
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	functionLoggerSinks, err := readConfiguration.GetFunctionLoggerSinks(functionconfig.NewConfig())
	suite.Require().NoError(err)

	expectedFunctionLoggerSinks := map[string]LoggerSinkWithLevel{
		"stdout": {
			Level: "info",
			Sink: LoggerSink{
				Kind: LoggerSinkKindStdout,
			},
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedFunctionLoggerSinks,
		&functionLoggerSinks,
		cmpopts.IgnoreUnexported(LoggerSinkWithLevel{})))
}

func (suite *PlatformConfigTestSuite) TestGetFunctionLoggerSinksWithFunctionConfig() {
	configurationContents := `
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
  functions:
  - level: info
    sink: stdout
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	functionConfig := functionconfig.NewConfig()
	functionConfig.Spec.LoggerSinks = []functionconfig.LoggerSink{
		{
			Level: "debug",
			Sink:  "staging-es",
		},
		{
			Level: "warn",
			Sink:  "stdout",
		},
	}

	functionLoggerSinks, err := readConfiguration.GetFunctionLoggerSinks(functionConfig)
	suite.Require().NoError(err)

	expectedFunctionLoggerSinks := map[string]LoggerSinkWithLevel{
		"stdout": {
			Level: "warn",
			Sink: LoggerSink{
				Kind: LoggerSinkKindStdout,
			},
		},
		"staging-es": {
			Level: "debug",
			Sink: LoggerSink{
				Kind: LoggerSinkKindElasticsearch,
				URL:  "http://10.0.0.1:9200",
			},
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedFunctionLoggerSinks,
		&functionLoggerSinks,
		cmpopts.IgnoreUnexported(LoggerSinkWithLevel{})))
}

func (suite *PlatformConfigTestSuite) TestGetFunctionLoggerSinksInvalidSink() {
	configurationContents := `
logger:
  sinks:
    stdout:
      kind: stdout
    staging-es:
      kind: elasticsearch
      url: http://10.0.0.1:9200
    prod-es:
      kind: elasticsearch
      url: http://20.0.1:9200
  functions:
  - level: info
    sink: blah
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	_, err = readConfiguration.GetFunctionLoggerSinks(functionconfig.NewConfig())
	suite.Require().Error(err)
}

func (suite *PlatformConfigTestSuite) TestGetSystemMetricSinks() {
	configurationContents := `
metrics:
  sinks:
    pushSink:
      kind: prometheusPush
      url: 10.0.0.1:30
      attributes:
        interval: "10s"
    pullSink:
      kind: prometheusPull
  system:
  - pushSink
  functions:
  - pullSink
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	systemMetricSinks, err := readConfiguration.GetSystemMetricSinks()
	suite.Require().NoError(err)

	expectedSystemMetricSinks := map[string]MetricSink{
		"pushSink": {
			Kind: "prometheusPush",
			URL:  "10.0.0.1:30",
			Attributes: map[string]interface{}{
				"interval": "10s",
			},
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedSystemMetricSinks, &systemMetricSinks, cmpopts.IgnoreUnexported(Config{})))
}

func (suite *PlatformConfigTestSuite) TestGetSystemMetricSinksInvalidSink() {
	configurationContents := `
metrics:
  sinks:
    pushSink:
      kind: prometheusPush
      url: 10.0.0.1:30
      attributes:
        interval: "10s"
    pullSink:
      kind: prometheusPull
  system:
  - blah
  functions:
  - pullSink
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	_, err = readConfiguration.GetSystemMetricSinks()
	suite.Require().Error(err)
}

func (suite *PlatformConfigTestSuite) TestGetFunctionMetricSinks() {
	configurationContents := `
metrics:
  sinks:
    pushSink:
      kind: prometheusPush
      url: 10.0.0.1:30
      attributes:
        interval: "10s"
    pullSink:
      kind: prometheusPull
  system:
  - pushSink
  functions:
  - pullSink
`

	var readConfiguration Config

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	functionMetricSinks, err := readConfiguration.GetFunctionMetricSinks()
	suite.Require().NoError(err)

	expectedFunctionMetricSinks := map[string]MetricSink{
		"pullSink": {
			Kind: "prometheusPull",
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedFunctionMetricSinks, &functionMetricSinks, cmpopts.IgnoreUnexported(Config{})))
}

func (suite *PlatformConfigTestSuite) TestFunctionAugmentedConfigs() {
	var readConfiguration Config
	zero := 0
	ten := 10
	minReadySeconds := 90
	configurationContents := fmt.Sprintf(`
functionAugmentedConfigs:
- labelSelector:
    matchLabels:
      nuclio.io/class: function
  kubernetes:
    deployment:
      spec:
        minReadySeconds: %d
- functionConfig:
    spec:
      minReplicas: %d
      maxReplicas: %d
`, minReadySeconds, zero, ten)

	// read configuration
	err := suite.reader.Read(bytes.NewBufferString(configurationContents), "yaml", &readConfiguration)
	suite.Require().NoError(err)

	expectedFunctionAugmentedConfigs := []LabelSelectorAndConfig{
		{

			// all function matches `nuclio.io/class: function` should have deployment spec of MinReadySeconds: 90
			v1.LabelSelector{
				MatchLabels: map[string]string{
					common.NuclioLabelKeyClass: "function",
				},
			},
			functionconfig.Config{},
			Kubernetes{
				Deployment: &appsv1.Deployment{
					Spec: appsv1.DeploymentSpec{
						MinReadySeconds: 90,
					},
				},
			},
		},
		{

			// set min replicas to 0 and max replicas to 10 for all functions
			v1.LabelSelector{},
			functionconfig.Config{
				Spec: functionconfig.Spec{MinReplicas: &zero, MaxReplicas: &ten},
			},
			Kubernetes{},
		},
	}

	suite.Require().Empty(cmp.Diff(&expectedFunctionAugmentedConfigs, &readConfiguration.FunctionAugmentedConfigs, cmpopts.IgnoreUnexported(Config{})))
}

func (suite *PlatformConfigTestSuite) TestEnrichContainerResources() {

	platformConfig := &Config{
		Kube: PlatformKubeConfig{
			DefaultFunctionPodResources: PodResourceRequirements{
				Requests: ResourceRequirements{
					CPU:    "25m",
					Memory: "1Mi",
				},
				Limits: ResourceRequirements{
					CPU:    "2",
					Memory: "20Gi",
				},
			},
		},
	}

	// prepare expected resource quantities
	expectedResources := map[string]apiresource.Quantity{}
	expectedResources["requestsCPU"] = apiresource.MustParse("25m")
	expectedResources["requestsMemory"] = apiresource.MustParse("1Mi")
	expectedResources["limitsCPU"] = apiresource.MustParse("2")
	expectedResources["limitsMemory"] = apiresource.MustParse("20Gi")

	resources := corev1.ResourceRequirements{}

	platformConfig.EnrichFunctionContainerResources(suite.ctx, suite.logger, &resources)

	suite.Require().Equal(expectedResources["requestsCPU"], resources.Requests["cpu"])
	suite.Require().Equal(expectedResources["requestsMemory"], resources.Requests["memory"])
	suite.Require().Equal(expectedResources["limitsCPU"], resources.Limits["cpu"])
	suite.Require().Equal(expectedResources["limitsMemory"], resources.Limits["memory"])
}

func (suite *PlatformConfigTestSuite) TestEnrichElasticSearchConfig() {
	testCases := []struct {
		name              string
		configurationYAML string
		envPassword       string
		expectedPassword  string
	}{
		{
			name: "overriddenByEnv",
			configurationYAML: `
kube:
  elasticSearchConfig:
    password: "preset-password"
`,
			envPassword:      "env-password",
			expectedPassword: "env-password",
		},
		{
			name: "fromEnv",
			configurationYAML: `
kube:
  elasticSearchConfig:
    password: ""
`,
			envPassword:      "env-password",
			expectedPassword: "env-password",
		},
		{
			name: "fromConfig",
			configurationYAML: `
kube:
  elasticSearchConfig:
    password: "config-password"
`,
			envPassword:      "",
			expectedPassword: "config-password",
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			if tc.envPassword != "" {
				os.Setenv("NUCLIO_ELASTIC_SEARCH_PASSWORD", tc.envPassword)
				defer os.Unsetenv("NUCLIO_ELASTIC_SEARCH_PASSWORD")
			}

			var readConfiguration Config

			err := suite.reader.Read(bytes.NewBufferString(tc.configurationYAML), "yaml", &readConfiguration)
			suite.Require().NoError(err)

			readConfiguration.enrichElasticSearchConfig()
			suite.Equal(tc.expectedPassword, readConfiguration.Kube.ElasticSearchConfig.Password)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestEnrichContainerResourcesWithoutDefaults() {

	platformConfig := &Config{}

	// prepare expected resource quantities
	expectedRequestsCPU := apiresource.MustParse("25m")
	expectedRequestsMemory := apiresource.MustParse("1Mi")

	resources := corev1.ResourceRequirements{}

	platformConfig.EnrichFunctionContainerResources(suite.ctx, suite.logger, &resources)

	suite.Require().Equal(expectedRequestsCPU, resources.Requests["cpu"])
	suite.Require().Equal(expectedRequestsMemory, resources.Requests["memory"])
	suite.Require().Empty(resources.Limits["cpu"])
	suite.Require().Empty(resources.Limits["memory"])
}

func (suite *PlatformConfigTestSuite) TestEnrichContainerResourcesPartialEnrichment() {

	platformConfig := &Config{
		Kube: PlatformKubeConfig{
			DefaultFunctionPodResources: PodResourceRequirements{
				Requests: ResourceRequirements{
					CPU:    "25m",
					Memory: "1Mi",
				},
				Limits: ResourceRequirements{
					CPU:    "2",
					Memory: "20Gi",
				},
			},
		},
	}

	// prepare expected resource quantities
	expectedResources := map[string]apiresource.Quantity{}
	expectedResources["requestsCPU"] = apiresource.MustParse("15m")
	expectedResources["requestsMemory"] = apiresource.MustParse("1Mi")
	expectedResources["limitsCPU"] = apiresource.MustParse("2")
	expectedResources["limitsMemory"] = apiresource.MustParse("15Gi")

	requestedMemoryLimit := apiresource.MustParse("15Gi")
	requestedCPURequest := apiresource.MustParse("15m")

	resources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			"memory": requestedMemoryLimit,
		},
		Requests: corev1.ResourceList{
			"cpu": requestedCPURequest,
		},
	}

	platformConfig.EnrichFunctionContainerResources(suite.ctx, suite.logger, &resources)

	suite.Require().Equal(expectedResources["requestsCPU"], resources.Requests["cpu"])
	suite.Require().Equal(expectedResources["requestsMemory"], resources.Requests["memory"])
	suite.Require().Equal(expectedResources["limitsCPU"], resources.Limits["cpu"])
	suite.Require().Equal(expectedResources["limitsMemory"], resources.Limits["memory"])
}

func (suite *PlatformConfigTestSuite) TestEnrichContainerResourcesPartialDefaults() {

	platformConfig := &Config{
		Kube: PlatformKubeConfig{
			DefaultFunctionPodResources: PodResourceRequirements{
				Requests: ResourceRequirements{
					Memory: "3Mi",
				},
				Limits: ResourceRequirements{
					CPU: "5",
				},
			},
		},
	}

	// prepare expected resource quantities
	expectedRequestsCPU := apiresource.MustParse("25m")
	expectedRequestsMemory := apiresource.MustParse("3Mi")
	expectedLimitsCPU := apiresource.MustParse("5")

	resources := corev1.ResourceRequirements{}

	platformConfig.EnrichFunctionContainerResources(suite.ctx, suite.logger, &resources)

	suite.Require().Equal(expectedRequestsCPU, resources.Requests["cpu"])
	suite.Require().Equal(expectedRequestsMemory, resources.Requests["memory"])
	suite.Require().Equal(expectedLimitsCPU, resources.Limits["cpu"])
	suite.Require().Empty(resources.Limits["memory"])
}

func (suite *PlatformConfigTestSuite) TestEnrichNewPlatformConfig() {
	testDefaultPlatformConfiguration := GetDefaultPlatformConfiguration()
	testDefaultReadinessProbe := testDefaultPlatformConfiguration.Kube.DefaultReadinessProbe
	testDefaultLivenessProbe := testDefaultPlatformConfiguration.Kube.DefaultLivenessProbe
	testNum := int32(17)

	for _, testCase := range []struct {
		name                  string
		platformConfig        *Config
		defaultPlatformConfig *Config
		expectedResult        *Config
	}{
		{
			name:                  "enrich all Probes in nil case",
			platformConfig:        &Config{},
			defaultPlatformConfig: testDefaultPlatformConfiguration,
			expectedResult: &Config{
				Kube: PlatformKubeConfig{
					DefaultReadinessProbe: testDefaultReadinessProbe,
					DefaultLivenessProbe:  testDefaultLivenessProbe,
				},
			},
		}, {
			name: "enrich defaults besides InitialDelaySeconds",
			platformConfig: &Config{
				Kube: PlatformKubeConfig{
					DefaultLivenessProbe: &corev1.Probe{
						InitialDelaySeconds: testNum,
					},
					DefaultReadinessProbe: &corev1.Probe{
						InitialDelaySeconds: testNum,
					},
				},
			},
			defaultPlatformConfig: testDefaultPlatformConfiguration,
			expectedResult: &Config{
				Kube: PlatformKubeConfig{
					DefaultReadinessProbe: suite.getTestProbeWithInitialDelayConfigured(testDefaultReadinessProbe, testNum),
					DefaultLivenessProbe:  suite.getTestProbeWithInitialDelayConfigured(testDefaultLivenessProbe, testNum),
				},
			},
		}, {
			name: "don't enrich probes",
			platformConfig: &Config{
				Kube: PlatformKubeConfig{
					DefaultReadinessProbe: suite.getTestProbe(testNum),
					DefaultLivenessProbe:  suite.getTestProbe(testNum),
				},
			},
			defaultPlatformConfig: testDefaultPlatformConfiguration,
			expectedResult: &Config{
				Kube: PlatformKubeConfig{
					DefaultReadinessProbe: suite.getTestProbe(testNum),
					DefaultLivenessProbe:  suite.getTestProbe(testNum),
				},
			},
		},
	} {
		suite.Run(testCase.name, func() {
			resultErr := testCase.platformConfig.EnrichPlatformConfig()
			suite.Require().NoError(resultErr)
			suite.Require().Equal(testCase.expectedResult.Kube.DefaultReadinessProbe, testCase.platformConfig.Kube.DefaultReadinessProbe)
			suite.Require().Equal(testCase.expectedResult.Kube.DefaultLivenessProbe, testCase.platformConfig.Kube.DefaultLivenessProbe)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestScaleToZeroReadinessPollIntervalEnrichment() {
	for _, testCase := range []struct {
		name             string
		configured       string
		expectEnrichErr  bool
		expectedInterval time.Duration
	}{
		{name: "default when unset", configured: "", expectedInterval: DefaultReadinessPollInterval},
		{name: "explicit value", configured: "500ms", expectedInterval: 500 * time.Millisecond},
		{name: "invalid duration errors", configured: "not-a-duration", expectEnrichErr: true},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{ScaleToZero: ScaleToZero{ReadinessPollInterval: testCase.configured}}
			err := config.EnrichPlatformConfig()
			if testCase.expectEnrichErr {
				suite.Require().Error(err)
				return
			}
			suite.Require().NoError(err)
			suite.Require().Equal(testCase.expectedInterval, config.GetScaleToZeroReadinessPollInterval())
		})
	}
}

func (suite *PlatformConfigTestSuite) TestScaleToZeroReadinessPollIntervalValidation() {
	config := &Config{
		RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
		ScaleToZero:       ScaleToZero{ReadinessPollInterval: "0s"},
	}
	suite.Require().NoError(config.EnrichPlatformConfig())
	suite.Require().Error(config.ValidatePlatformConfig())
}

func (suite *PlatformConfigTestSuite) TestEnrichRuntimeBaseImages() {
	testCases := []struct {
		name               string
		baseImages         map[string]string
		expectedBaseImages map[string]string
	}{
		{
			name:               "no base images configured",
			baseImages:         nil,
			expectedBaseImages: map[string]string{},
		},
		{
			name: "base images configured",
			baseImages: map[string]string{
				"python:3.12": "custom-python:3.12",
			},
			expectedBaseImages: map[string]string{
				"python:3.12": "custom-python:3.12",
			},
		},
		{
			name: "not explicit version python base image",
			baseImages: map[string]string{
				"python": "custom-python:latest",
			},
			expectedBaseImages: map[string]string{
				"python": "custom-python:latest",
			},
		},
		{
			name: "python with multiple explicit versions",
			baseImages: map[string]string{
				"python:3.11": "custom-python:3.11",
				"python:3.12": "custom-python:3.12",
			},
			expectedBaseImages: map[string]string{
				"python:3.11": "custom-python:3.11",
				"python:3.12": "custom-python:3.12",
			},
		},
		{
			name: "multiple runtimes with and without overlaps",
			baseImages: map[string]string{
				"python:3.12": "custom-python:latest",
				"golang:1.20": "custom-golang:1.20",
				"nodejs":      "custom-nodejs:latest",
			},
			expectedBaseImages: map[string]string{
				"python:3.12": "custom-python:latest",
				"golang:1.20": "custom-golang:1.20",
				"nodejs":      "custom-nodejs:latest",
			},
		},
	}

	for _, testCase := range testCases {
		suite.Run(testCase.name, func() {
			testConfig := &Config{RuntimeBaseImages: testCase.baseImages}
			testConfig.enrichRuntimeBaseImages()
			suite.Require().Equal(suite.getTestExpectedRuntimeBaseImages(testCase.expectedBaseImages), testConfig.RuntimeBaseImages)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestDefaultJavaRuntimeBaseImageIsRegistryQualified() {
	config := Config{}
	suite.Require().Equal("docker.io/library/eclipse-temurin:25-jre-noble",
		config.getDefaultRuntimeBaseImages()[common.RuntimeJava])
}

func (suite *PlatformConfigTestSuite) getTestExpectedRuntimeBaseImages(testRuntimeBaseImages map[string]string) map[string]string {
	config := Config{}
	expectedImages := config.getDefaultRuntimeBaseImages()
	for runtimeName, defaultRuntime := range testRuntimeBaseImages {
		expectedImages[runtimeName] = defaultRuntime
	}

	return expectedImages
}

func (suite *PlatformConfigTestSuite) getTestProbeWithInitialDelayConfigured(testDefaultProbe *corev1.Probe, initialDelaySeconds int32) *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: initialDelaySeconds,
		TimeoutSeconds:      testDefaultProbe.TimeoutSeconds,
		PeriodSeconds:       testDefaultProbe.PeriodSeconds,
		FailureThreshold:    testDefaultProbe.FailureThreshold,
	}
}

func (suite *PlatformConfigTestSuite) getTestProbe(probeValue int32) *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: probeValue,
		TimeoutSeconds:      probeValue,
		PeriodSeconds:       probeValue,
		FailureThreshold:    probeValue,
	}
}

func (suite *PlatformConfigTestSuite) TestEnrichElasticSearchConfigAPIKey() {
	testCases := []struct {
		name           string
		configYAML     string
		envAPIKey      string
		expectedAPIKey string
	}{
		{
			name: "apiKeyFromConfig",
			configYAML: `
kube:
  elasticSearchConfig:
    apiKey: "config-api-key"
`,
			envAPIKey:      "",
			expectedAPIKey: "config-api-key",
		},
		{
			name: "apiKeyFromEnv",
			configYAML: `
kube:
  elasticSearchConfig:
    apiKey: ""
`,
			envAPIKey:      "env-api-key",
			expectedAPIKey: "env-api-key",
		},
		{
			name: "apiKeyEnvOverridesConfig",
			configYAML: `
kube:
  elasticSearchConfig:
    apiKey: "config-api-key"
`,
			envAPIKey:      "env-api-key",
			expectedAPIKey: "env-api-key",
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			if tc.envAPIKey != "" {
				os.Setenv("NUCLIO_ELASTIC_SEARCH_API_KEY", tc.envAPIKey)
				defer os.Unsetenv("NUCLIO_ELASTIC_SEARCH_API_KEY")
			}

			var readConfiguration Config
			err := suite.reader.Read(bytes.NewBufferString(tc.configYAML), "yaml", &readConfiguration)
			suite.Require().NoError(err)

			readConfiguration.enrichElasticSearchConfig()
			suite.Equal(tc.expectedAPIKey, readConfiguration.Kube.ElasticSearchConfig.APIKey)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestElasticSearchConfigValidateMutualExclusivity() {
	testCases := []struct {
		name        string
		config      *ElasticSearchConfig
		envPassword string
		envAPIKey   string
		expectError bool
	}{
		{
			name:        "neitherConfigured",
			config:      &ElasticSearchConfig{},
			expectError: false,
		},
		{
			name:        "onlyPasswordInConfig",
			config:      &ElasticSearchConfig{Password: "secret"},
			expectError: false,
		},
		{
			name:        "onlyAPIKeyInConfig",
			config:      &ElasticSearchConfig{APIKey: "my-api-key"},
			expectError: false,
		},
		{
			name:        "bothInConfig",
			config:      &ElasticSearchConfig{Password: "secret", APIKey: "my-api-key"},
			expectError: true,
		},
		{
			name:        "passwordInConfigAPIKeyInEnv",
			config:      &ElasticSearchConfig{Password: "secret"},
			envAPIKey:   "env-api-key",
			expectError: true,
		},
		{
			name:        "apiKeyInConfigPasswordInEnv",
			config:      &ElasticSearchConfig{APIKey: "my-api-key"},
			envPassword: "env-password",
			expectError: true,
		},
		{
			name:        "nilConfig",
			config:      nil,
			expectError: false,
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			if tc.envPassword != "" {
				os.Setenv("NUCLIO_ELASTIC_SEARCH_PASSWORD", tc.envPassword)
				defer os.Unsetenv("NUCLIO_ELASTIC_SEARCH_PASSWORD")
			}
			if tc.envAPIKey != "" {
				os.Setenv("NUCLIO_ELASTIC_SEARCH_API_KEY", tc.envAPIKey)
				defer os.Unsetenv("NUCLIO_ELASTIC_SEARCH_API_KEY")
			}

			err := tc.config.Validate()
			if tc.expectError {
				suite.Require().Error(err)
				suite.Contains(err.Error(), "mutually exclusive")
			} else {
				suite.Require().NoError(err)
			}
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigElasticSearchMutualExclusivity() {
	config := &Config{
		RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
		Kube: PlatformKubeConfig{
			ElasticSearchConfig: &ElasticSearchConfig{
				Password: "secret",
				APIKey:   "my-api-key",
			},
		},
	}
	err := config.ValidatePlatformConfig()
	suite.Require().Error(err)
	suite.Contains(err.Error(), "Elasticsearch config")
}

func (suite *PlatformConfigTestSuite) TestElasticSearchConfigMarshalJSONRedactsSecrets() {
	testCases := []struct {
		name   string
		config ElasticSearchConfig
	}{
		{
			name:   "passwordOnly",
			config: ElasticSearchConfig{URL: "https://es:9200", Username: "elastic", Password: "super-secret"},
		},
		{
			name:   "apiKeyOnly",
			config: ElasticSearchConfig{URL: "https://es:9200", Username: "elastic", APIKey: "super-secret-key"},
		},
		{
			name:   "bothSet",
			config: ElasticSearchConfig{Password: "super-secret", APIKey: "super-secret-key"},
		},
		{
			name:   "neitherSet",
			config: ElasticSearchConfig{URL: "https://es:9200", Username: "elastic"},
		},
	}

	for _, tc := range testCases {
		suite.Run(tc.name, func() {
			originalPassword := tc.config.Password
			originalAPIKey := tc.config.APIKey

			encoded, err := json.Marshal(tc.config)
			suite.Require().NoError(err)
			encodedStr := string(encoded)

			if originalPassword != "" {
				suite.Contains(encodedStr, `"password":"[redacted]"`)
				suite.NotContains(encodedStr, originalPassword)
			} else {
				suite.NotContains(encodedStr, `"password"`)
			}

			if originalAPIKey != "" {
				suite.Contains(encodedStr, `"apiKey":"[redacted]"`)
				suite.NotContains(encodedStr, originalAPIKey)
			} else {
				suite.NotContains(encodedStr, `"apiKey"`)
			}

			// non-secret fields must pass through untouched
			if tc.config.URL != "" {
				suite.Contains(encodedStr, `"url":"`+tc.config.URL+`"`)
			}
			if tc.config.Username != "" {
				suite.Contains(encodedStr, `"username":"`+tc.config.Username+`"`)
			}

			// marshaling must never mutate the live credentials
			suite.Equal(originalPassword, tc.config.Password)
			suite.Equal(originalAPIKey, tc.config.APIKey)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestElasticSearchConfigMarshalJSONNilPointer() {
	var nilConfig *ElasticSearchConfig
	encoded, err := json.Marshal(nilConfig)
	suite.Require().NoError(err)
	suite.Equal("null", string(encoded))

	kubeConfig := PlatformKubeConfig{}
	encoded, err = json.Marshal(kubeConfig)
	suite.Require().NoError(err)
	suite.NotContains(string(encoded), "elasticSearchConfig")
}

func (suite *PlatformConfigTestSuite) TestConfigMarshalJSONRedactsSecretsThroughNesting() {
	config := &Config{
		IguazioSessionCookie: "super-secret-session-token",
		Kube: PlatformKubeConfig{
			ElasticSearchConfig: &ElasticSearchConfig{
				Password: "super-secret-es-password",
				APIKey:   "super-secret-es-key",
			},
		},
		Opa: &opa.Config{
			Config: &opaclient.Config{
				OverrideHeaderValue: "super-secret-opa-header",
			},
		},
	}

	encoded, err := json.Marshal(config)
	suite.Require().NoError(err)
	encodedStr := string(encoded)

	suite.NotContains(encodedStr, "super-secret-session-token")
	suite.NotContains(encodedStr, "super-secret-es-password")
	suite.NotContains(encodedStr, "super-secret-es-key")
	suite.NotContains(encodedStr, "super-secret-opa-header")
	suite.Contains(encodedStr, `"iguazioSessionCookie":"[redacted]"`)
	suite.Contains(encodedStr, `"password":"[redacted]"`)
	suite.Contains(encodedStr, `"apiKey":"[redacted]"`)
	suite.Contains(encodedStr, `"overrideHeaderValue":"[redacted]"`)

	// marshaling must never mutate the live config
	suite.Equal("super-secret-session-token", config.IguazioSessionCookie)
	suite.Equal("super-secret-es-password", config.Kube.ElasticSearchConfig.Password)
	suite.Equal("super-secret-opa-header", config.Opa.OverrideHeaderValue)
}

func (suite *PlatformConfigTestSuite) TestConfigMarshalJSONThroughLoggerRedactsSecrets() {
	var buf bytes.Buffer
	testLogger, err := nucliozap.NewNuclioZap("test", "json", nil, &buf, &buf, nucliozap.InfoLevel)
	suite.Require().NoError(err)

	config := &Config{
		Kube: PlatformKubeConfig{
			ElasticSearchConfig: &ElasticSearchConfig{
				Username: "elastic",
				Password: "super-secret-es-password",
			},
		},
	}

	testLogger.InfoWith("Starting dashboard", "platformConfiguration", config)

	logLine := buf.String()
	suite.NotContains(logLine, "super-secret-es-password")
	suite.Contains(logLine, `password\":\"[redacted]`)
}

func (suite *PlatformConfigTestSuite) TestElasticSearchConfigStringRedactsSecrets() {
	config := ElasticSearchConfig{Username: "elastic", Password: "super-secret-es-password", APIKey: "super-secret-es-key"}

	// %+v is the exact verb a nuclio-zap logger sink configured with a flattened
	// VarGroupMode uses to render arguments, bypassing MarshalJSON entirely - the
	// Stringer implementation must catch what MarshalJSON alone would miss.
	rendered := fmt.Sprintf("%+v", config)
	suite.NotContains(rendered, "super-secret-es-password")
	suite.NotContains(rendered, "super-secret-es-key")
	suite.Contains(rendered, `"password":"[redacted]"`)
	suite.Contains(rendered, `"apiKey":"[redacted]"`)
}

func (suite *PlatformConfigTestSuite) TestConfigStringRedactsSecretsUnderPlusV() {
	config := Config{
		IguazioSessionCookie: "super-secret-session-token",
		Kube: PlatformKubeConfig{
			ElasticSearchConfig: &ElasticSearchConfig{
				Password: "super-secret-es-password",
			},
		},
		Opa: &opa.Config{
			Config: &opaclient.Config{OverrideHeaderValue: "super-secret-opa-header"},
		},
	}

	rendered := fmt.Sprintf("%+v", config)
	suite.NotContains(rendered, "super-secret-session-token")
	suite.NotContains(rendered, "super-secret-es-password")
	suite.NotContains(rendered, "super-secret-opa-header")
	suite.Contains(rendered, redactedSecretValue)
}

func (suite *PlatformConfigTestSuite) TestTrustsLeaderOrigin() {
	matchingSession := &iguazio.AbstractSession{Username: "orca-sa"}
	mismatchedSession := &iguazio.AbstractSession{Username: "someone-else"}

	for _, testCase := range []struct {
		name           string
		projectsLeader *ProjectsLeader
		session        auth.Session
		expected       bool
	}{
		{
			name:           "nil ProjectsLeader trusts unconditionally",
			projectsLeader: nil,
			session:        nil,
			expected:       true,
		}, {
			name:           "mlrun kind trusts unconditionally, even with a nil session",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindMlrun, Identity: "orca-sa"},
			session:        nil,
			expected:       true,
		}, {
			name:           "iguazio kind trusts unconditionally, even with a mismatched session",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindIguazio, Identity: "orca-sa"},
			session:        mismatchedSession,
			expected:       true,
		}, {
			name:           "mock kind trusts unconditionally",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindMock},
			session:        nil,
			expected:       true,
		}, {
			name:           "oris kind with matching session is trusted",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris, Identity: "orca-sa"},
			session:        matchingSession,
			expected:       true,
		}, {
			name:           "oris kind with mismatched session is rejected",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris, Identity: "orca-sa"},
			session:        mismatchedSession,
			expected:       false,
		}, {
			name:           "oris kind with nil session is rejected",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris, Identity: "orca-sa"},
			session:        nil,
			expected:       false,
		}, {
			name:           "oris kind with empty Identity is rejected even given a session",
			projectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris},
			session:        matchingSession,
			expected:       false,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.Require().Equal(testCase.expected, testCase.projectsLeader.TrustsLeaderOrigin(testCase.session))
		})
	}
}

func (suite *PlatformConfigTestSuite) TestEnrichAndValidateProjectsLeaderConfigOrisRequiresIdentity() {
	config := &Config{
		ProjectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris},
	}
	suite.Require().Error(config.EnrichPlatformConfig())
}

func (suite *PlatformConfigTestSuite) TestEnrichAndValidateProjectsLeaderConfigOrisWithIdentity() {
	config := &Config{
		ProjectsLeader: &ProjectsLeader{Kind: ProjectsLeaderKindOris, Identity: "orca-sa"},
	}
	err := config.EnrichPlatformConfig()
	suite.Require().NoError(err)
	suite.Require().Equal(DefaultProjectSync2PCEnabled, config.ProjectsLeader.ProjectSync2PCEnabled)
}

func (suite *PlatformConfigTestSuite) TestGetIssuerConfigMapPrefix() {
	for _, testCase := range []struct {
		name           string
		prefix         string
		expectedPrefix string
	}{
		{name: "default", expectedPrefix: DefaultIssuerConfigMapPrefix},
		{name: "configured", prefix: "custom-issuers-", expectedPrefix: "custom-issuers-"},
	} {
		suite.Run(testCase.name, func() {
			authentication := &Authentication{IssuerConfigMapPrefix: testCase.prefix}
			suite.Require().Equal(testCase.expectedPrefix, authentication.GetIssuerConfigMapPrefix())
		})
	}
}

func (suite *PlatformConfigTestSuite) TestEnrichAuthenticationDefaultMode() {
	for _, testCase := range []struct {
		name         string
		config       *Config
		expectedMode auth.AuthenticationMode
	}{
		{name: "none", config: &Config{}, expectedMode: auth.AuthenticationModeNone},
		{name: "api enrich", config: &Config{Authentication: &Authentication{DefaultMode: auth.AuthenticationModeAPI}}, expectedMode: auth.AuthenticationModeAPI},
	} {
		suite.Run(testCase.name, func() {
			suite.Require().NoError(testCase.config.EnrichPlatformConfig())
			suite.Require().NotNil(testCase.config.Authentication)
			suite.Require().Equal(testCase.expectedMode, testCase.config.Authentication.DefaultMode)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigDefaultMode() {
	for _, testCase := range []struct {
		name        string
		mode        auth.AuthenticationMode
		expectError bool
	}{
		{name: "none", mode: auth.AuthenticationModeNone},
		{name: "api", mode: auth.AuthenticationModeAPI},
		{name: "browser", mode: auth.AuthenticationModeBrowser},
		{name: "basicAuth rejected as default", mode: auth.AuthenticationModeBasicAuth, expectError: true},
		{name: "external rejected as default", mode: auth.AuthenticationModeExternal, expectError: true},
		{name: "invalid", mode: "bogus", expectError: true},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Authentication: &Authentication{
					FunctionAuthenticationEnabled: true,
					AuthSidecarImage:              "nuclio/auth-proxy:latest",
					AuthURL:                       "http://auth-service:8080",
					SignInURL:                     "http://signin-service:8080",
					DefaultMode:                   testCase.mode,
				},
				Kube: PlatformKubeConfig{DefaultCronTriggerServiceAccount: "nuclio-cron"},
			}
			err := config.ValidatePlatformConfig()
			if testCase.expectError {
				suite.Require().Error(err)
				suite.Contains(err.Error(), "authentication config")
				return
			}
			suite.Require().NoError(err)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigDefaultCronTriggerServiceAccount() {
	for _, testCase := range []struct {
		name                          string
		functionAuthenticationEnabled bool
		defaultServiceAccount         string
		forbiddenServiceAccounts      []string
		expectedError                 string
	}{
		{
			name:                          "valid default",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "nuclio-cron",
		},
		{
			name:                          "empty default accepted",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "  ",
		},
		{
			name:                          "default not in the forbidden list",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "nuclio-cron",
			forbiddenServiceAccounts:      []string{"nuclio", "mlrun-api"},
		},
		{
			name:                          "forbidden default rejected",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "nuclio-cron",
			forbiddenServiceAccounts:      []string{"nuclio", "nuclio-cron"},
			expectedError:                 "Default cron trigger service account is forbidden: nuclio-cron",
		},
		{
			name:                          "forbidden check is case and space insensitive",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         " nuclio-cron ",
			forbiddenServiceAccounts:      []string{" NUCLIO-cron"},
			expectedError:                 "Default cron trigger service account is forbidden",
		},
		{
			name:                          "invalid name rejected",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "nuclio-cron;reboot",
			expectedError:                 "Default cron trigger service account is invalid",
		},
		{
			name:                          "uppercase name rejected as invalid",
			functionAuthenticationEnabled: true,
			defaultServiceAccount:         "Nuclio-Cron",
			expectedError:                 "Default cron trigger service account is invalid",
		},
		{
			name:                          "not validated when function authentication is disabled",
			functionAuthenticationEnabled: false,
			defaultServiceAccount:         "nuclio-cron;reboot",
			forbiddenServiceAccounts:      []string{"nuclio-cron"},
		},
		{
			name:                          "not required when function authentication is disabled",
			functionAuthenticationEnabled: false,
			defaultServiceAccount:         "",
		},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Authentication: &Authentication{
					FunctionAuthenticationEnabled: testCase.functionAuthenticationEnabled,
					AuthSidecarImage:              "nuclio/auth-proxy:latest",
					AuthURL:                       "http://auth-service:8080",
					SignInURL:                     "http://signin-service:8080",
					DefaultMode:                   auth.AuthenticationModeAPI,
				},
				Kube: PlatformKubeConfig{
					DefaultCronTriggerServiceAccount: testCase.defaultServiceAccount,
					DefaultForbiddenServiceAccounts:  testCase.forbiddenServiceAccounts,
				},
			}

			err := config.ValidatePlatformConfig()
			if testCase.expectedError == "" {
				suite.Require().NoError(err)
				return
			}
			suite.Require().Error(err)
			suite.Require().Contains(errors.GetErrorStackString(err, -1), testCase.expectedError)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigAuthSidecarImage() {
	for _, testCase := range []struct {
		name             string
		authSidecarImage string
		expectError      bool
	}{
		{name: "empty image rejected", authSidecarImage: "", expectError: true},
		{name: "image set", authSidecarImage: "nuclio/auth-proxy:latest"},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Authentication: &Authentication{
					FunctionAuthenticationEnabled: true,
					AuthSidecarImage:              testCase.authSidecarImage,
					DefaultMode:                   auth.AuthenticationModeNone,
					AuthURL:                       "http://auth-service:8080",
					SignInURL:                     "http://signin-service:8080",
				},
				Kube: PlatformKubeConfig{DefaultCronTriggerServiceAccount: "nuclio-cron"},
			}
			err := config.ValidatePlatformConfig()
			if testCase.expectError {
				suite.Require().Error(err)
				suite.Contains(err.Error(), "authentication config")
				return
			}
			suite.Require().NoError(err)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigAuthURL() {
	for _, testCase := range []struct {
		name        string
		authURL     string
		expectError bool
	}{
		{name: "valid http URL", authURL: "http://auth-service:8080"},
		{name: "valid https URL", authURL: "https://auth-service:8080"},
		{name: "url.Parse accepts path-only strings", authURL: "not a url"},
		{name: "empty authURL not allowed", authURL: "", expectError: true},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Authentication: &Authentication{
					FunctionAuthenticationEnabled: true,
					AuthSidecarImage:              "nuclio/auth-proxy:latest",
					AuthURL:                       testCase.authURL,
					SignInURL:                     "http://signin-service:8080",
					DefaultMode:                   auth.AuthenticationModeNone,
				},
				Kube: PlatformKubeConfig{DefaultCronTriggerServiceAccount: "nuclio-cron"},
			}
			err := config.ValidatePlatformConfig()
			if testCase.expectError {
				suite.Require().Error(err)
				suite.Contains(err.Error(), "authentication config")
				return
			}
			suite.Require().NoError(err)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigSignInURL() {
	for _, testCase := range []struct {
		name        string
		signInURL   string
		expectError bool
	}{
		{name: "valid http URL", signInURL: "http://signin-service:8080"},
		{name: "valid https URL", signInURL: "https://signin-service:8080"},
		{name: "url.Parse accepts path-only strings", signInURL: "not a url"},
		{name: "empty signInURL not allowed", signInURL: "", expectError: true},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Authentication: &Authentication{
					FunctionAuthenticationEnabled: true,
					AuthSidecarImage:              "nuclio/auth-proxy:latest",
					AuthURL:                       "http://auth-service:8080",
					SignInURL:                     testCase.signInURL,
					DefaultMode:                   auth.AuthenticationModeNone,
				},
				Kube: PlatformKubeConfig{DefaultCronTriggerServiceAccount: "nuclio-cron"},
			}
			err := config.ValidatePlatformConfig()
			if testCase.expectError {
				suite.Require().Error(err)
				suite.Contains(err.Error(), "authentication config")
				return
			}
			suite.Require().NoError(err)
		})
	}
}

func (suite *PlatformConfigTestSuite) TestValidatePlatformConfigDefaultFunctionPodLabels() {
	for _, testCase := range []struct {
		name          string
		podLabels     map[string]string
		expectedError string
	}{
		{
			name: "nil labels accepted",
		},
		{
			name:      "valid prefixed label accepted",
			podLabels: map[string]string{"azure.workload.identity/use": "true"},
		},
		{
			name:      "empty value accepted",
			podLabels: map[string]string{"some-label": ""},
		},
		{
			name:      "subdomain of the reserved prefix accepted",
			podLabels: map[string]string{"sub.nuclio.io/x": "y"},
		},
		{
			name:          "invalid key rejected",
			podLabels:     map[string]string{"bad key!": "value"},
			expectedError: "Invalid key: bad key!",
		},
		{
			name:          "invalid value rejected",
			podLabels:     map[string]string{"some-label": "bad value!"},
			expectedError: "Invalid value: bad value!",
		},
		{
			name:          "nuclio function name key rejected",
			podLabels:     map[string]string{common.NuclioResourceLabelKeyFunctionName: "x"},
			expectedError: "Default function pod label key nuclio.io/function-name uses the reserved prefix",
		},
		{
			name:          "any nuclio prefixed key rejected",
			podLabels:     map[string]string{"nuclio.io/anything": "x"},
			expectedError: "Default function pod label key nuclio.io/anything uses the reserved prefix",
		},
	} {
		suite.Run(testCase.name, func() {
			config := &Config{
				RuntimeBaseImages: map[string]string{"test-runtime": "test-image"},
				Kube: PlatformKubeConfig{
					DefaultFunctionPodLabels: testCase.podLabels,
				},
			}

			err := config.ValidatePlatformConfig()
			if testCase.expectedError == "" {
				suite.Require().NoError(err)
				return
			}
			suite.Require().Error(err)
			suite.Require().Contains(errors.GetErrorStackString(err, -1), testCase.expectedError)
		})
	}
}

func TestPlatformConfigTestSuite(t *testing.T) {
	suite.Run(t, new(PlatformConfigTestSuite))
}
