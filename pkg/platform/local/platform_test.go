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

package local

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/nuclio/nuclio/pkg/cmdrunner"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/dockerclient"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform"
	"github.com/nuclio/nuclio/pkg/platform/abstract"
	"github.com/nuclio/nuclio/pkg/platform/local/client"
	mockplatform "github.com/nuclio/nuclio/pkg/platform/mock"
	"github.com/nuclio/nuclio/pkg/platformconfig"

	"github.com/nuclio/logger"
	"github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	"k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

type localPlatformTestSuite struct {
	suite.Suite
	abstractPlatform *abstract.Platform
	logger           logger.Logger
	mockedPlatform   *mockplatform.Platform
	cmdRunner        *cmdrunner.MockRunner
	dockerClient     *dockerclient.MockDockerClient
	platform         *Platform
	ctx              context.Context
}

func (suite *localPlatformTestSuite) SetupSuite() {
	var err error
	common.SetVersionFromEnv()
	suite.logger, err = nucliozap.NewNuclioZapTest("test")
	suite.Require().NoError(err, "Logger should create successfully")
	suite.ctx = context.Background()
}

func (suite *localPlatformTestSuite) SetupTest() {
	var err error
	platformConfig := &platformconfig.Config{}
	err = platformConfig.EnrichPlatformConfig()
	suite.Require().NoError(err, "Could not enrich platform config")
	suite.mockedPlatform = &mockplatform.Platform{}
	abstractPlatform, err := abstract.NewPlatform(suite.logger, suite.mockedPlatform, platformConfig, "")
	suite.Require().NoError(err, "Could not create platform")

	suite.abstractPlatform = abstractPlatform
	suite.cmdRunner = cmdrunner.NewMockRunner()
	suite.dockerClient = dockerclient.NewMockDockerClient()
	suite.platform, err = NewPlatform(suite.ctx, suite.logger, platformConfig, "")
	suite.Require().NoError(err, "Could not create platform")
	suite.platform.cmdRunner = suite.cmdRunner
	suite.platform.dockerClient = suite.dockerClient
}

func (suite *localPlatformTestSuite) TearDownTest() {
	suite.cmdRunner.AssertExpectations(suite.T())
	suite.dockerClient.AssertExpectations(suite.T())
}

func (suite *localPlatformTestSuite) TestResolveFunctionSpecRequestCPUs() {
	for _, testCase := range []struct {
		name         string
		cpus         string
		expectedCPUs string
	}{
		{
			name:         "CPU - empty",
			cpus:         "",
			expectedCPUs: "",
		},
		{
			name:         "CPU - integer",
			cpus:         "1",
			expectedCPUs: "1.0",
		},
		{
			name:         "CPU - float",
			cpus:         "1.5",
			expectedCPUs: "1.5",
		},
		{
			name:         "CPU - float 2",
			cpus:         ".5",
			expectedCPUs: "0.5",
		},
		{
			// support up to 5 digits after the decimal point
			name:         "CPU - float 3",
			cpus:         "3.14159265",
			expectedCPUs: "3.141593",
		},
	} {
		suite.Run(testCase.name, func() {
			resourceLimits := v1.ResourceList{}
			if testCase.cpus != "" {
				quantity, err := resource.ParseQuantity(testCase.cpus)
				suite.Require().NoError(err, "Could not parse quantity")
				resourceLimits[v1.ResourceCPU] = quantity
			}
			cpus := suite.platform.resolveFunctionSpecRequestCPUs(functionconfig.Spec{
				Resources: v1.ResourceRequirements{
					Limits: resourceLimits,
				},
			})
			suite.Require().Equal(testCase.expectedCPUs, cpus)
		})
	}
}

func (suite *localPlatformTestSuite) TestResolveFunctionSpecRequestMemory() {
	for _, testCase := range []struct {
		name           string
		memory         string
		expectedMemory string
	}{
		{
			name:           "Memory - empty",
			memory:         "",
			expectedMemory: "",
		},
		{
			name:           "Memory - 1Gi",
			memory:         "1Gi",
			expectedMemory: "1073741824b",
		},
		{
			name:           "Memory - 1G",
			memory:         "1G",
			expectedMemory: "1000000000b",
		},
	} {
		suite.Run(testCase.name, func() {
			resourceLimits := v1.ResourceList{}
			if testCase.memory != "" {
				quantity, err := resource.ParseQuantity(testCase.memory)
				suite.Require().NoError(err, "Could not parse quantity")
				resourceLimits[v1.ResourceMemory] = quantity
			}
			cpus := suite.platform.resolveFunctionSpecRequestMemory(functionconfig.Spec{
				Resources: v1.ResourceRequirements{
					Limits: resourceLimits,
				},
			})
			suite.Require().Equal(testCase.expectedMemory, cpus)
		})
	}
}

func (suite *localPlatformTestSuite) TestVeryBigFunction() {

	// a small hack to set up local storage reader
	_, _ = suite.platform.localStore.GetFunctions(&functionconfig.Meta{})

	config := &functionconfig.ConfigWithStatus{
		Config: functionconfig.Config{
			Spec: functionconfig.Spec{
				Build: functionconfig.Build{
					FunctionSourceCode: strings.Repeat("t", 200000),
				},
			},
		},
	}

	err := suite.platform.localStore.CreateOrUpdateFunction(config)
	suite.Require().NoError(err)

	// check that function can be parsed successfully
	_, err = suite.platform.localStore.GetFunctions(&functionconfig.Meta{Namespace: "nuclio"})
	suite.Require().NoError(err)
}

func (suite *localPlatformTestSuite) TestRefreshInvocationStatusOfHealthyFunction() {
	readyStatus := func(httpPort int, internalInvocationURL string, externalInvocationURLs ...string) functionconfig.Status {
		return functionconfig.Status{
			State:                  functionconfig.FunctionStateReady,
			HTTPPort:               httpPort,
			InternalInvocationURLs: []string{internalInvocationURL},
			ExternalInvocationURLs: externalInvocationURLs,
		}
	}
	unhealthy := func(status functionconfig.Status) functionconfig.Status {
		status.State = functionconfig.FunctionStateUnhealthy
		status.Message = string(common.FunctionStateMessageUnhealthy)
		return status
	}
	deployedStatus := readyStatus(32768, "172.17.0.3:8080", "0.0.0.0:32768")

	for _, testCase := range []struct {
		name              string
		status            functionconfig.Status
		containerPort     int
		networkMode       string
		networks          map[string]*dockerclient.EndpointSettings
		expectedStatus    functionconfig.Status
		expectStoreUpdate bool

		// state of the function in the store, if it differs from the one which is being checked
		storedState functionconfig.FunctionState
	}{
		{
			name:          "nothing changed",
			status:        deployedStatus,
			containerPort: 32768,
			networks:      map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.3"}},
		},
		{
			name:              "port changed",
			status:            readyStatus(32768, "172.17.0.3:8080", "10.0.0.1:32768", "0.0.0.0:32768"),
			containerPort:     32769,
			networks:          map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.3"}},
			expectedStatus:    readyStatus(32769, "172.17.0.3:8080", "10.0.0.1:32769", "0.0.0.0:32769"),
			expectStoreUpdate: true,
		},
		{
			name:              "IP address changed",
			status:            deployedStatus,
			containerPort:     32768,
			networks:          map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.4"}},
			expectedStatus:    readyStatus(32768, "172.17.0.4:8080", "0.0.0.0:32768"),
			expectStoreUpdate: true,
		},
		{
			name:          "container connected to another network",
			status:        deployedStatus,
			containerPort: 32768,
			networks: map[string]*dockerclient.EndpointSettings{
				"another": {IPAddress: "172.16.0.5"},
				"bridge":  {IPAddress: "172.17.0.3"},
			},
		},
		{
			name:          "IP address changed on the function network while connected to another one",
			status:        deployedStatus,
			containerPort: 32768,
			networkMode:   "function-network",
			networks: map[string]*dockerclient.EndpointSettings{
				"bridge":           {IPAddress: "172.17.0.3"},
				"function-network": {IPAddress: "172.20.0.4"},
			},
			expectedStatus:    readyStatus(32768, "172.20.0.4:8080", "0.0.0.0:32768"),
			expectStoreUpdate: true,
		},
		{
			name:     "port is not published",
			status:   readyStatus(0, "172.17.0.3:8080"),
			networks: map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.3"}},
		},
		{
			name:          "container has no IP address",
			status:        deployedStatus,
			containerPort: 32768,
		},
		{
			name:          "function is being redeployed",
			status:        deployedStatus,
			containerPort: 32769,
			networks:      map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.3"}},
			storedState:   functionconfig.FunctionStateBuilding,
		},
		{
			name:              "unhealthy function, port and IP address changed",
			status:            unhealthy(deployedStatus),
			containerPort:     32769,
			networks:          map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.4"}},
			expectedStatus:    readyStatus(32769, "172.17.0.4:8080", "0.0.0.0:32769"),
			expectStoreUpdate: true,
		},
		{
			name:              "unhealthy function, nothing changed",
			status:            unhealthy(deployedStatus),
			containerPort:     32768,
			networks:          map[string]*dockerclient.EndpointSettings{"bridge": {IPAddress: "172.17.0.3"}},
			expectedStatus:    deployedStatus,
			expectStoreUpdate: true,
		},
	} {
		suite.Run(testCase.name, func() {
			functionConfig := functionconfig.Config{
				Meta: functionconfig.Meta{Name: "some-function", Namespace: "nuclio"},
			}

			// the stored configuration is newer than the one which is being checked
			storedFunction := functionconfig.ConfigWithStatus{Config: functionConfig, Status: testCase.status}
			storedFunction.Spec.Image = "redeployed-image"
			if testCase.storedState != "" {
				storedFunction.Status.State = testCase.storedState
			}

			dockerClient := &functionContainerDockerClient{
				MockDockerClient: dockerclient.NewMockDockerClient(),
				containers: []dockerclient.Container{
					{
						HostConfig:      &dockerclient.HostConfig{NetworkMode: testCase.networkMode},
						NetworkSettings: &dockerclient.NetworkSettings{Networks: testCase.networks},
					},
				},
				port:           testCase.containerPort,
				storedFunction: storedFunction,
			}
			suite.useDockerClient(dockerClient)

			function, err := platform.NewAbstractFunction(suite.logger,
				suite.platform,
				&functionConfig,
				&testCase.status,
				nil)
			suite.Require().NoError(err)

			if testCase.status.State == functionconfig.FunctionStateReady {
				err = suite.platform.checkAndSetFunctionUnhealthy("some-container-id", function)
			} else {
				err = suite.platform.checkAndSetFunctionHealthy("some-container-id", function)
			}
			suite.Require().NoError(err)

			if !testCase.expectStoreUpdate {
				suite.Require().Empty(dockerClient.writtenFunctions)
				return
			}
			suite.Require().Len(dockerClient.writtenFunctions, 1)
			suite.Require().Equal(testCase.expectedStatus, dockerClient.writtenFunctions[0].Status)
			if testCase.status.State == functionconfig.FunctionStateReady {
				suite.Require().Equal("redeployed-image", dockerClient.writtenFunctions[0].Spec.Image)
			}
		})
	}

	suite.Run("container stopped after the health check", func() {
		dockerClient := &functionContainerDockerClient{MockDockerClient: dockerclient.NewMockDockerClient()}
		suite.useDockerClient(dockerClient)

		function, err := platform.NewAbstractFunction(suite.logger,
			suite.platform,
			&functionconfig.Config{},
			&deployedStatus,
			nil)
		suite.Require().NoError(err)

		suite.Require().Error(suite.platform.checkAndSetFunctionUnhealthy("some-container-id", function))
		suite.Require().Error(suite.platform.checkAndSetFunctionHealthy("some-container-id", function))
		suite.Require().Empty(dockerClient.writtenFunctions)
	})
}

func (suite *localPlatformTestSuite) useDockerClient(dockerClient dockerclient.Client) {
	var err error
	suite.platform.dockerClient = dockerClient
	suite.platform.localStore, err = client.NewStore(suite.logger, suite.platform, dockerClient, "")
	suite.Require().NoError(err)
}

// functionContainerDockerClient serves the container of a healthy function and acts as the local store of the function
type functionContainerDockerClient struct {
	*dockerclient.MockDockerClient
	containers       []dockerclient.Container
	port             int
	storedFunction   functionconfig.ConfigWithStatus
	writtenFunctions []functionconfig.ConfigWithStatus
}

func (c *functionContainerDockerClient) GetContainers(options *dockerclient.GetContainerOptions) (
	[]dockerclient.Container, error) {
	return c.containers, nil
}

func (c *functionContainerDockerClient) GetContainerPort(container *dockerclient.Container, boundPort int) (int, error) {
	return c.port, nil
}

func (c *functionContainerDockerClient) ExecInContainer(containerID string, execOptions *dockerclient.ExecOptions) error {
	serializedFunction, err := json.Marshal(c.storedFunction)
	if err != nil {
		return err
	}
	*execOptions.Stdout = base64.StdEncoding.EncodeToString(serializedFunction) + "\n"
	return nil
}

func (c *functionContainerDockerClient) CopyObjectsToContainer(containerName string,
	objectsToCopy map[string]string) error {
	for localPath := range objectsToCopy {
		encodedFunction, err := os.ReadFile(localPath)
		if err != nil {
			return err
		}
		serializedFunction, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encodedFunction)))
		if err != nil {
			return err
		}
		var function functionconfig.ConfigWithStatus
		if err := json.Unmarshal(serializedFunction, &function); err != nil {
			return err
		}
		c.writtenFunctions = append(c.writtenFunctions, function)
	}
	return nil
}

func TestKubePlatformTestSuite(t *testing.T) {
	suite.Run(t, new(localPlatformTestSuite))
}
