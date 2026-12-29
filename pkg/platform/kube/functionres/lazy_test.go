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

package functionres

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/authproxy"
	"github.com/nuclio/nuclio/pkg/auth/iguazio/v4/serviceaccounttoken"
	authutils "github.com/nuclio/nuclio/pkg/auth/utils"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/annotations"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform/abstract"
	platformkube "github.com/nuclio/nuclio/pkg/platform/kube"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	"github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioiofake "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned/fake"
	"github.com/nuclio/nuclio/pkg/platformconfig"
	"github.com/nuclio/nuclio/pkg/processor"
	processorconfig "github.com/nuclio/nuclio/pkg/processor/config"

	"dario.cat/mergo"
	"github.com/google/go-cmp/cmp"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	appsv1 "k8s.io/api/apps/v1"
	autosv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

type mockedPlatformConfigurationProvider struct {
	platformConfiguration *platformconfig.Config
}

func (c *mockedPlatformConfigurationProvider) GetPlatformConfigurationName() string {
	return "mocked-platform-configuration"
}

func (c *mockedPlatformConfigurationProvider) GetPlatformConfiguration() *platformconfig.Config {
	return c.platformConfiguration
}

type lazyTestSuite struct {
	suite.Suite
	logger        logger.Logger
	client        *lazyClient
	kubeClientSet *fake.Clientset
	ctx           context.Context
}

func (suite *lazyTestSuite) SetupTest() {
	var err error
	suite.logger, err = nucliozap.NewNuclioZapTest("test")
	suite.Require().NoError(err)

	suite.kubeClientSet = fake.NewSimpleClientset()
	// create client
	lazyClientInstance, err := NewLazyClient(suite.logger,
		kube.NewClientWithRetryFromClient(suite.kubeClientSet),
		nuclioiofake.NewSimpleClientset())
	suite.Require().NoError(err)
	suite.client = lazyClientInstance.(*lazyClient)
	suite.ctx = context.Background()

	// use the default platform configuration
	defaultPlatformConfiguration, err := platformconfig.NewPlatformConfig("")
	suite.Require().NoError(err)
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: defaultPlatformConfiguration,
	})

	// don't wait for too long
	suite.client.nodeScaleUpSleepTimeout = 100 * time.Millisecond
}

func (suite *lazyTestSuite) TestNodeConstrains() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
	functionInstance.Spec.NodeName = "some-node-name"
	functionInstance.Spec.NodeSelector = map[string]string{
		"some-key": "some-value",
	}
	functionInstance.Spec.Affinity = &v1.Affinity{
		NodeAffinity: &v1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
				NodeSelectorTerms: []v1.NodeSelectorTerm{
					{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key: "req-key",
								Values: []string{
									"a",
									"b",
								},
							},
						},
					},
				},
			},
		},
	}
	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(resources)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	// ensure fields were passed
	deployment.Spec.Template.Spec.NodeName = functionInstance.Spec.NodeName
	deployment.Spec.Template.Spec.NodeSelector = functionInstance.Spec.NodeSelector
	deployment.Spec.Template.Spec.Affinity = functionInstance.Spec.Affinity
}

func (suite *lazyTestSuite) TestRuntimeClassName() {
	runtimeClassName := "nvidia"
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
	functionInstance.Spec.RuntimeClassName = &runtimeClassName

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(resources)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Equal(&runtimeClassName, deployment.Spec.Template.Spec.RuntimeClassName)
}

func (suite *lazyTestSuite) TestRuntimeClassNameNil() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(resources)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Nil(deployment.Spec.Template.Spec.RuntimeClassName)
}

func (suite *lazyTestSuite) TestImagePullSecretsList() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
	functionInstance.Status.EnrichedImagePullSecrets = []string{"secret-a", "secret-b", "secret-c"}

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(resources)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Equal([]v1.LocalObjectReference{
		{Name: "secret-a"},
		{Name: "secret-b"},
		{Name: "secret-c"},
	}, deployment.Spec.Template.Spec.ImagePullSecrets)
}

func (suite *lazyTestSuite) TestImagePullSecretsEmptyWhenNotEnriched() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotEmpty(resources)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Empty(deployment.Spec.Template.Spec.ImagePullSecrets)
}

func (suite *lazyTestSuite) TestEnrichIngressWithDefaultAnnotations() {
	defaultIngressAnnotations := map[string]string{
		"a": "b",
	}
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Kube: platformconfig.PlatformKubeConfig{
				DefaultHTTPIngressAnnotations: defaultIngressAnnotations,
			},
		},
	})
	for _, testCase := range []struct {
		name                               string
		functionIngressAnnotations         map[string]string
		expectedFunctionIngressAnnotations map[string]string
	}{
		{
			name: "sanity-no-override-with-value",
			functionIngressAnnotations: map[string]string{
				"a": "c",
			},
			expectedFunctionIngressAnnotations: map[string]string{
				"a":                               "c",
				common.NuclioAnnotationKeyVersion: common.GetNuclioVersion(),
			},
		},
		{
			name: "sanity-no-override-empty-value",
			functionIngressAnnotations: map[string]string{
				"a": "",
			},
			expectedFunctionIngressAnnotations: map[string]string{
				"a":                               "",
				common.NuclioAnnotationKeyVersion: common.GetNuclioVersion(),
			},
		},
		{
			name: "override",
			functionIngressAnnotations: map[string]string{
				"x": "y",
			},
			expectedFunctionIngressAnnotations: func() map[string]string {
				ingressAnnotations := map[string]string{
					"x": "y",
				}
				err := mergo.Merge(&ingressAnnotations, &defaultIngressAnnotations)
				suite.Require().NoError(err)
				ingressAnnotations[common.NuclioAnnotationKeyVersion] = common.GetNuclioVersion()
				return ingressAnnotations
			}(),
		},
	} {
		suite.Run(testCase.name, func() {
			function := suite.generateFunctionWithIngress(testCase.name, "", testCase.functionIngressAnnotations)
			functionLabels := suite.client.getFunctionLabels(&function)
			functionLabels[common.NuclioResourceLabelKeyFunctionName] = function.Name

			// create the ingress
			ingressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, functionLabels, &function)
			suite.Require().NoError(err)
			suite.Require().NotNil(ingressInstance)
			suite.Require().NotEmpty(ingressInstance.Annotations)

			// make sure user function annotations exists
			suite.Require().Equal(testCase.expectedFunctionIngressAnnotations,
				ingressInstance.Annotations)
		})
	}
}

func (suite *lazyTestSuite) TestEnrichIngressWithDefaultIngressClassName() {
	defaultIngressClassName := "my-ingress-class"
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Kube: platformconfig.PlatformKubeConfig{
				DefaultHTTPIngressClassName: defaultIngressClassName,
			},
		},
	})

	function := suite.generateFunctionWithIngress("function-name", "", nil)
	functionLabels := suite.client.getFunctionLabels(&function)
	functionLabels[common.NuclioResourceLabelKeyFunctionName] = function.Name

	// "create the ingress
	ingressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, functionLabels, &function)
	suite.Require().NoError(err)
	suite.Require().NotNil(ingressInstance)
	suite.Require().Equal(defaultIngressClassName, *ingressInstance.Spec.IngressClassName)
}

func (suite *lazyTestSuite) TestEnrichIngressTLS() {
	sslRedirectAnnotation := annotations.NginxSSLRedirect

	for _, testCase := range []struct {
		name              string
		enableSSLRedirect bool
		tlsSecret         string
	}{
		{
			name:              "no-tls-secret-no-ssl-redirect",
			enableSSLRedirect: false,
			tlsSecret:         "",
		},
		{
			name:              "no-tls-secret-ssl-redirect",
			enableSSLRedirect: true,
			tlsSecret:         "",
		},
		{
			name:              "tls-secret-no-ssl-redirect",
			enableSSLRedirect: false,
			tlsSecret:         "my-tls-secret",
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					IngressConfig: platformconfig.IngressConfig{
						TLSSecret:         testCase.tlsSecret,
						EnableSSLRedirect: testCase.enableSSLRedirect,
					},
				},
			})
			host := "something.com"
			function := suite.generateFunctionWithIngress(testCase.name, host, nil)
			functionLabels := suite.client.getFunctionLabels(&function)

			ingressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, functionLabels, &function)
			suite.Require().NoError(err)
			suite.Require().NotNil(ingressInstance)

			if testCase.enableSSLRedirect {
				suite.Require().Equal("true", ingressInstance.Annotations[sslRedirectAnnotation])
			} else {
				suite.Require().NotContains(ingressInstance.Annotations, sslRedirectAnnotation)
			}
			if testCase.tlsSecret != "" {
				suite.Require().Equal(testCase.tlsSecret, ingressInstance.Spec.TLS[0].SecretName)
				suite.Require().Equal(host, ingressInstance.Spec.TLS[0].Hosts[0])
			} else {
				suite.Require().Empty(ingressInstance.Spec.TLS)
			}
		})
	}
}

func (suite *lazyTestSuite) TestEnrichIngressWithDefaultTLSSecret() {
	tlsSecretName := "my-secret"
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			IngressConfig: platformconfig.IngressConfig{
				TLSSecret:         tlsSecretName,
				EnableSSLRedirect: true,
			},
		},
	})
	one := 1
	defaultHTTPTrigger := functionconfig.GetDefaultHTTPTrigger()
	defaultHTTPTrigger.Attributes = map[string]interface{}{
		"ingresses": map[string]interface{}{
			"0": map[string]interface{}{
				"host":  "something.com",
				"paths": []string{"/"},
			},
		},
	}
	function := nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-function",
		},
		Spec: functionconfig.Spec{
			Replicas: &one,
			Triggers: map[string]functionconfig.Trigger{
				defaultHTTPTrigger.Name: defaultHTTPTrigger,
			},
		},
	}
	// "create the ingress
	ingressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, map[string]string{}, &function)
	suite.Require().NoError(err)
	suite.Require().NotNil(ingressInstance)

	// make sure default TLS secret exists
	sslRedirectAnnotation := annotations.NginxSSLRedirect
	suite.Require().Equal(ingressInstance.Spec.TLS[0].SecretName, tlsSecretName)
	suite.Require().Contains(ingressInstance.Annotations, sslRedirectAnnotation)
	suite.Require().Equal("true", ingressInstance.Annotations[sslRedirectAnnotation])
}

func (suite *lazyTestSuite) TestNoChanges() {
	one := 1
	volumeName := "my-volume"
	defaultHTTPTrigger := functionconfig.GetDefaultHTTPTrigger()
	defaultHTTPTrigger.Attributes = map[string]interface{}{
		"ingresses": map[string]interface{}{
			"0": map[string]interface{}{
				"hostTemplate": common.DefaultIngressHostTemplate,
				"paths":        []string{"/"},
			},
		},
	}
	function := nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-function",
			Namespace: "test-namespace",
			Labels: map[string]string{

				// we want the created ingress host to exceed the length limitation
				common.NuclioResourceLabelKeyProjectName: common.GenerateRandomString(60, common.SmallLettersAndNumbers),
			},
		},
		Spec: functionconfig.Spec{
			Replicas: &one,
			Triggers: map[string]functionconfig.Trigger{
				defaultHTTPTrigger.Name: defaultHTTPTrigger,
			},
			Volumes: []functionconfig.Volume{
				{
					Volume: v1.Volume{
						Name: volumeName,
						VolumeSource: v1.VolumeSource{
							FlexVolume: &v1.FlexVolumeSource{
								Driver: "v3io/fuse",
								Options: map[string]string{
									"container": "users",
									"subPath":   "/",
									"accessKey": "$ref:/spec/volumes/bla/bla",
								},
							},
						},
					},
					VolumeMount: v1.VolumeMount{
						Name:      volumeName,
						MountPath: "/tmp/vol-1",
					},
				},
			},
			LivenessProbe:  platformconfig.DefaultLivenessProbeConfiguration,
			ReadinessProbe: platformconfig.DefaultReadinessProbeConfiguration,
		},
	}
	functionLabels := suite.client.getFunctionLabels(&function)
	functionLabels[common.NuclioResourceLabelKeyFunctionName] = function.Name

	// mock volume secret creation
	_, err := suite.kubeClientSet.CoreV1().Secrets("test-namespace").Create(suite.ctx, &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-volume-secret",
			Labels: map[string]string{
				common.NuclioResourceLabelKeyFunctionName: function.Name,
				common.NuclioResourceLabelKeyProjectName:  function.Labels[common.NuclioResourceLabelKeyProjectName],
				common.NuclioResourceLabelKeyVolumeName:   volumeName,
			},
			CreationTimestamp: metav1.Time{
				Time: time.Now(),
			},
		},
	}, metav1.CreateOptions{})
	suite.Require().NoError(err)

	// logs are spammy, let them
	prevLevel := suite.logger.(*nucliozap.NuclioZap).GetLevel()
	suite.logger.(*nucliozap.NuclioZap).SetLevel(nucliozap.InfoLevel)
	defer suite.logger.(*nucliozap.NuclioZap).SetLevel(prevLevel)

	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Kube: platformconfig.PlatformKubeConfig{
				DefaultHTTPIngressHostTemplate: "{{ .ResourceName }}-{{ .ProjectName }}.test-nuclio.com",
			},
		},
	})

	// "create" the ingress
	ingressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, functionLabels, &function)
	suite.Require().NoError(err)
	suite.Require().NotNil(ingressInstance)

	// "create" the deployment
	deploymentInstance, err := suite.client.createOrUpdateDeployment(suite.ctx,
		functionLabels,
		&function)
	suite.Require().NoError(err)
	suite.Require().NotNil(deploymentInstance)

	// make sure no changes were applied for 1000 times of re-apply deployment.
	for i := 0; i < 1000; i++ {

		// "update" the ingress
		updatedIngressInstance, err := suite.client.createOrUpdateIngress(suite.ctx, functionLabels, &function)
		suite.Require().NoError(err)
		suite.Require().NotNil(updatedIngressInstance)

		// ensure no changes
		suite.Require().Empty(cmp.Diff(ingressInstance, updatedIngressInstance))

		// "update" the deployment
		updatedDeploymentInstance, err := suite.client.createOrUpdateDeployment(suite.ctx,
			functionLabels,
			&function)
		suite.Require().NoError(err)
		suite.Require().NotNil(updatedDeploymentInstance)

		// make sure access key is still present in the function spec volume options
		suite.Require().Contains(function.Spec.Volumes[0].Volume.FlexVolume.Options, "accessKey")

		// make sure flex volume doesn't contain access key
		for _, volume := range updatedDeploymentInstance.Spec.Template.Spec.Volumes {
			if volume.Name == volumeName {
				suite.Require().NotContains(volume.FlexVolume.Options, "accessKey")
				break
			}
		}

		// ensure no changes
		suite.Require().Empty(cmp.Diff(deploymentInstance, updatedDeploymentInstance))
	}
}

func (suite *lazyTestSuite) TestNoTriggers() {
	ingressMeta := metav1.ObjectMeta{}
	ingressSpec := networkingv1.IngressSpec{}

	// function instance has no triggers
	functionInstance := nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{}

	// get labels
	labels := map[string]string{
		common.NuclioLabelKeyFunctionVersion: "latest",
	}

	err := suite.client.populateIngressConfig(suite.ctx,
		labels,
		&functionInstance,
		&ingressMeta,
		&ingressSpec)

	suite.Require().NoError(err)
	suite.Require().Len(ingressSpec.Rules, 0)
}

func (suite *lazyTestSuite) TestTriggerDefinedNoIngresses() {
	ingressMeta := metav1.ObjectMeta{}
	ingressSpec := networkingv1.IngressSpec{}

	// function instance has no triggers
	functionInstance := nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"mh": {
			Kind: "http",
		},
	}

	// get labels
	labels := map[string]string{
		common.NuclioLabelKeyFunctionVersion: "latest",
	}

	// ensure no ingress rules are populated
	err := suite.client.populateIngressConfig(suite.ctx,
		labels,
		&functionInstance,
		&ingressMeta,
		&ingressSpec)
	suite.Require().NoError(err)
	suite.Require().Len(ingressSpec.Rules, 0)
}

func (suite *lazyTestSuite) TestScaleToZeroSpecificAnnotations() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			ScaleToZero: platformconfig.ScaleToZero{
				HTTPTriggerIngressAnnotations: map[string]string{
					"something": "added",
				},
			},
		},
	})

	zero := 0
	one := 1
	ingressMeta := metav1.ObjectMeta{}
	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Spec.MinReplicas = &zero
	functionInstance.Spec.MaxReplicas = &one
	functionInstance.Name = "func-name"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"http": functionconfig.GetDefaultHTTPTrigger(),
	}

	functionLabels := suite.client.getFunctionLabels(functionInstance)
	err := suite.client.populateIngressConfig(suite.ctx,
		functionLabels,
		functionInstance,
		&ingressMeta,
		&networkingv1.IngressSpec{})
	suite.Require().NoError(err)
	suite.Require().Equal("added", ingressMeta.Annotations["something"])
}

// TestFunctionAuthenticationEnabled verifies the auth-proxy gate: the platform-wide feature flag AND a
// function-level authenticationMode (other than none/unset) on the HTTP trigger must both hold.
func (suite *lazyTestSuite) TestFunctionAuthenticationEnabled() {
	for _, testCase := range []struct {
		name                          string
		functionAuthenticationEnabled bool
		authenticationMode            string
		noHTTPTrigger                 bool
		expected                      bool
	}{
		{
			name:                          "disabled when feature flag is off",
			functionAuthenticationEnabled: false,
			authenticationMode:            string(auth.AuthenticationModeBasicAuth),
		},
		{
			name:                          "disabled when authenticationMode is none",
			functionAuthenticationEnabled: true,
			authenticationMode:            string(auth.AuthenticationModeNone),
		},
		{
			name:                          "disabled when authenticationMode is unset",
			functionAuthenticationEnabled: true,
		},
		{
			name:                          "disabled when there is no HTTP trigger",
			functionAuthenticationEnabled: true,
			authenticationMode:            string(auth.AuthenticationModeBasicAuth),
			noHTTPTrigger:                 true,
		},
		{
			name:                          "enabled for basicAuth",
			functionAuthenticationEnabled: true,
			authenticationMode:            string(auth.AuthenticationModeBasicAuth),
			expected:                      true,
		},
		{
			name:                          "enabled for api",
			functionAuthenticationEnabled: true,
			authenticationMode:            string(auth.AuthenticationModeAPI),
			expected:                      true,
		},
		{
			name:                          "enabled for browser",
			functionAuthenticationEnabled: true,
			authenticationMode:            string(auth.AuthenticationModeBrowser),
			expected:                      true,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthenticationEnabled,
					},
				},
			})

			functionInstance := &nuclioio.NuclioFunction{}
			if !testCase.noHTTPTrigger {
				httpTrigger := functionconfig.GetDefaultHTTPTrigger()
				httpTrigger.Attributes = map[string]interface{}{
					auth.AttributeAuthenticationMode: testCase.authenticationMode,
				}
				functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
					"http": httpTrigger,
				}
			}

			suite.Require().Equal(testCase.expected, suite.client.functionAuthenticationEnabled(functionInstance))
		})
	}
}

// TestGetFunctionLabelsStripsMigrationLabels pins that migration labels never reach the rendered resources.
// They would end up in the service selector, which an update rewrites without touching the labels of the
// running pods - leaving the service with no pods at all.
func (suite *lazyTestSuite) TestGetFunctionLabelsStripsMigrationLabels() {
	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Name = "func"
	functionInstance.Labels = map[string]string{
		common.NuclioResourceLabelKeyProjectName:                       "some-project",
		common.NuclioLabelKeyMigrationFunctionAuth:                     common.NuclioLabelValueMigrationApplied,
		common.NuclioLabelKeyMigrationPrefix + "some-future-migration": "true",
	}

	functionLabels := suite.client.getFunctionLabels(functionInstance)

	suite.Require().Equal("some-project", functionLabels[common.NuclioResourceLabelKeyProjectName])
	for labelKey := range functionLabels {
		suite.Require().NotContains(labelKey, common.NuclioLabelKeyMigrationPrefix)
	}
}

// TestGetFunctionLabelsStripsTrustedIssuerLabel pins that the trusted issuer label stays on the function CRD and
// never reaches the rendered resources, so a change of the function's issuer can't leave the service selecting no pods.
func (suite *lazyTestSuite) TestGetFunctionLabelsStripsTrustedIssuerLabel() {
	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Name = "func"
	functionInstance.Labels = map[string]string{
		common.NuclioResourceLabelKeyProjectName:   "some-project",
		common.NuclioResourceLabelKeyTrustedIssuer: "some-issuer",
	}

	functionLabels := suite.client.getFunctionLabels(functionInstance)

	suite.Require().Equal("some-project", functionLabels[common.NuclioResourceLabelKeyProjectName])
	suite.Require().NotContains(functionLabels, common.NuclioResourceLabelKeyTrustedIssuer)
}

// TestIsCRDOnlyLabel verifies which function labels are kept on the CRD only.
func (suite *lazyTestSuite) TestIsCRDOnlyLabel() {
	for _, testCase := range []struct {
		name     string
		labelKey string
		expected bool
	}{
		{name: "migration label", labelKey: common.NuclioLabelKeyMigrationPrefix + "something", expected: true},
		{name: "trusted issuer label", labelKey: common.NuclioResourceLabelKeyTrustedIssuer, expected: true},
		{name: "project name label", labelKey: common.NuclioResourceLabelKeyProjectName, expected: false},
		{name: "user label", labelKey: "my-label", expected: false},
	} {
		suite.Run(testCase.name, func() {
			suite.Require().Equal(testCase.expected, isCRDOnlyLabel(testCase.labelKey))
		})
	}
}

// TestInjectAuthProxySidecar verifies the auth-proxy sidecar is appended with the expected image/args/ports,
// and that the config-restore env var is only set for basicAuth mode (api/browser have no credentials to
// restore).
func (suite *lazyTestSuite) TestInjectAuthProxySidecar() {
	for _, testCase := range []struct {
		name                string
		authenticationMode  auth.AuthenticationMode
		expectedRestoreEnvs []v1.EnvVar
		expectAuthURLArgs   bool
	}{
		{
			name:               "basicAuth restores config from the mounted secret",
			authenticationMode: auth.AuthenticationModeBasicAuth,
			expectedRestoreEnvs: []v1.EnvVar{
				{Name: common.RestoreConfigFromSecretEnvVar, Value: "true"},
			},
		},
		{
			name:               "external mode neither restores anything nor calls the auth-url",
			authenticationMode: auth.AuthenticationModeExternal,
		},
		{
			name:               "api mode does not need to restore anything, and calls the auth-url",
			authenticationMode: auth.AuthenticationModeAPI,
			expectAuthURLArgs:  true,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: true,
						AuthSidecarImage:              "nuclio/auth-proxy:latest",
						AuthURL:                       "http://auth.example.com",
						SignInURL:                     "http://signin.example.com",
						AuthKind:                      auth.KindIguazio,
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(testCase.authenticationMode),
				auth.AttributeAuthentication: map[string]interface{}{
					auth.AttributeExternal: map[string]interface{}{auth.AttributeIssuer: "my-issuer"},
				},
			}
			functionInstance := &nuclioio.NuclioFunction{}
			functionInstance.Name = "func-name"
			functionInstance.Labels = map[string]string{common.NuclioResourceLabelKeyProjectName: "my-project"}
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
				"http": httpTrigger,
			}

			deploymentSpec := &appsv1.DeploymentSpec{
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						Containers: []v1.Container{
							{Name: common.FunctionContainerName},
						},
					},
				},
			}

			suite.Require().NoError(suite.client.injectAuthProxySidecar(suite.ctx, functionInstance, deploymentSpec, nil))

			suite.Require().Len(deploymentSpec.Template.Spec.Containers, 2)
			sidecar := deploymentSpec.Template.Spec.Containers[1]
			suite.Require().Equal(abstract.AuthProxySidecarContainerName, sidecar.Name)
			suite.Require().Equal("nuclio/auth-proxy:latest", sidecar.Image)
			suite.Require().Contains(sidecar.Args, "--mode=reverseProxy")
			suite.Require().Contains(sidecar.Args, fmt.Sprintf("--routes=%d=http://127.0.0.1:%d",
				abstract.AuthProxyProcessorListenPort,
				abstract.FunctionContainerHTTPPort))
			suite.Require().Contains(sidecar.Args, fmt.Sprintf("--auth-mode=%s", testCase.authenticationMode))
			if testCase.expectAuthURLArgs {
				suite.Require().Contains(sidecar.Args, "--auth-url=http://auth.example.com")
				suite.Require().Contains(sidecar.Args, "--signin-url=http://signin.example.com")
				suite.Require().Contains(sidecar.Args, fmt.Sprintf("--auth-kind=%s", auth.KindIguazio))
			} else {
				for _, arg := range sidecar.Args {
					suite.Require().NotContains(arg, "--auth-url")
					suite.Require().NotContains(arg, "--signin-url")
					suite.Require().NotContains(arg, "--auth-kind")
				}
			}
			suite.Require().Equal([]v1.ContainerPort{
				{
					Name:          abstract.AuthProxySidecarPortName(abstract.AuthProxyProcessorListenPort),
					ContainerPort: abstract.AuthProxyProcessorListenPort,
					Protocol:      v1.ProtocolTCP,
				},
			}, sidecar.Ports)
			suite.Require().Equal(testCase.expectedRestoreEnvs, sidecar.Env)
		})
	}
}

// TestInjectAuthProxySidecarMountsIssuer verifies that an external-mode function gets the project's issuer ConfigMap
// mounted on the auth-proxy only (as issuer.json), and that other modes get no issuer volume.
func (suite *lazyTestSuite) TestInjectAuthProxySidecarMountsIssuer() {
	for _, testCase := range []struct {
		name               string
		authenticationMode auth.AuthenticationMode
		expectIssuerMount  bool
	}{
		{name: "external mounts the issuer", authenticationMode: auth.AuthenticationModeExternal, expectIssuerMount: true},
		{name: "basicAuth has no issuer", authenticationMode: auth.AuthenticationModeBasicAuth},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: true,
						AuthSidecarImage:              "nuclio/auth-proxy:latest",
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(testCase.authenticationMode),
				auth.AttributeAuthentication: map[string]interface{}{
					auth.AttributeExternal: map[string]interface{}{auth.AttributeIssuer: "my-issuer"},
				},
			}
			functionInstance := &nuclioio.NuclioFunction{}
			functionInstance.Name = "func-name"
			functionInstance.Labels = map[string]string{common.NuclioResourceLabelKeyProjectName: "my-project"}
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{"http": httpTrigger}

			deploymentSpec := &appsv1.DeploymentSpec{
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						Containers: []v1.Container{{Name: common.FunctionContainerName}},
					},
				},
			}

			// the processor's mounts, shared with the sidecar
			processorMounts := []v1.VolumeMount{{Name: "processor-config-volume", MountPath: "/etc/nuclio/config/processor"}}
			suite.Require().NoError(suite.client.injectAuthProxySidecar(suite.ctx, functionInstance, deploymentSpec, processorMounts))

			sidecar := deploymentSpec.Template.Spec.Containers[1]
			if !testCase.expectIssuerMount {
				suite.Require().Empty(deploymentSpec.Template.Spec.Volumes)
				suite.Require().Equal(processorMounts, sidecar.VolumeMounts)
				return
			}

			suite.Require().Equal([]v1.Volume{
				{
					Name: issuerVolumeName,
					VolumeSource: v1.VolumeSource{
						ConfigMap: &v1.ConfigMapVolumeSource{
							LocalObjectReference: v1.LocalObjectReference{Name: "nuclio-project-trusted-issuers-my-project"},
							Items:                []v1.KeyToPath{{Key: "my-issuer", Path: "issuer.json"}},
						},
					},
				},
			}, deploymentSpec.Template.Spec.Volumes)
			suite.Require().Contains(sidecar.VolumeMounts,
				v1.VolumeMount{Name: issuerVolumeName, MountPath: "/etc/nuclio/config/issuer", ReadOnly: true})
			suite.Require().Contains(sidecar.Args, "--issuer-config="+auth.DefaultIssuerConfigPath)

			// the shared mounts slice is left untouched
			suite.Require().Len(processorMounts, 1)
		})
	}
}

// TestInjectAuthProxySidecarFrontsSidecarPorts verifies the auth-proxy also listens for every user sidecar
// port, forwarding each to that sidecar over loopback, and declares the matching container ports.
func (suite *lazyTestSuite) TestInjectAuthProxySidecarFrontsSidecarPorts() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Authentication: &platformconfig.Authentication{
				FunctionAuthenticationEnabled: true,
				AuthSidecarImage:              "nuclio/auth-proxy:latest",
			},
		},
	})

	functionInstance := suite.compileAuthenticatedFunction()

	// listen ports are handed out in spec order, so sidecar-a's port gets the first port of the band
	functionInstance.Spec.Sidecars = []*v1.Container{
		{
			Name: "sidecar-a",
			Ports: []v1.ContainerPort{
				{Name: "port-high", ContainerPort: 9000, Protocol: v1.ProtocolTCP},
			},
		},
		{
			Name: "sidecar-b",
			Ports: []v1.ContainerPort{
				{Name: "port-low", ContainerPort: 8050, Protocol: v1.ProtocolTCP},
			},
		},
	}

	deploymentSpec := suite.compileDeploymentSpecWithFunctionContainer()
	suite.Require().NoError(suite.client.injectAuthProxySidecar(suite.ctx, functionInstance, deploymentSpec, nil))

	suite.Require().Len(deploymentSpec.Template.Spec.Containers, 2)
	sidecar := deploymentSpec.Template.Spec.Containers[1]

	suite.Require().Contains(sidecar.Args, fmt.Sprintf("--routes=%d=http://127.0.0.1:%d,%d=http://127.0.0.1:9000,%d=http://127.0.0.1:8050",
		abstract.AuthProxyProcessorListenPort,
		abstract.FunctionContainerHTTPPort,
		abstract.AuthProxySidecarListenPortRangeStart,
		abstract.AuthProxySidecarListenPortRangeStart+1))

	suite.Require().Equal([]v1.ContainerPort{
		{
			Name:          abstract.AuthProxySidecarPortName(abstract.AuthProxyProcessorListenPort),
			ContainerPort: abstract.AuthProxyProcessorListenPort,
			Protocol:      v1.ProtocolTCP,
		},
		{
			Name:          abstract.AuthProxySidecarPortName(abstract.AuthProxySidecarListenPortRangeStart),
			ContainerPort: abstract.AuthProxySidecarListenPortRangeStart,
			Protocol:      v1.ProtocolTCP,
		},
		{
			Name:          abstract.AuthProxySidecarPortName(abstract.AuthProxySidecarListenPortRangeStart + 1),
			ContainerPort: abstract.AuthProxySidecarListenPortRangeStart + 1,
			Protocol:      v1.ProtocolTCP,
		},
	}, sidecar.Ports)
}

// TestInjectAuthProxySidecarFailsOnBadSidecarPort verifies an unusable sidecar port fails the injection
// outright: the proxy must front every port the Service publishes, so a partially fronted pod - which would
// leave a sidecar port reachable without authentication - is never built.
func (suite *lazyTestSuite) TestInjectAuthProxySidecarFailsOnBadSidecarPort() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Authentication: &platformconfig.Authentication{
				FunctionAuthenticationEnabled: true,
				AuthSidecarImage:              "nuclio/auth-proxy:latest",
			},
		},
	})

	functionInstance := suite.compileAuthenticatedFunction()
	functionInstance.Spec.Sidecars = []*v1.Container{
		{
			Name: "sidecar-a",
			Ports: []v1.ContainerPort{
				{Name: "reserved", ContainerPort: abstract.AuthProxySidecarListenPortRangeStart},
			},
		},
	}

	deploymentSpec := suite.compileDeploymentSpecWithFunctionContainer()
	err := suite.client.injectAuthProxySidecar(suite.ctx, functionInstance, deploymentSpec, nil)

	suite.Require().Error(err)
	suite.Require().Len(deploymentSpec.Template.Spec.Containers, 1)
}

// TestAuthProxyRoutes verifies the route set: the processor's route always comes first and takes the band's
// first slot, sidecar routes are assigned the slots after it in spec order, and the band's limits are
// enforced. Every route forwards to the port its container already binds - none is asked to rebind.
func (suite *lazyTestSuite) TestAuthProxyRoutes() {
	for _, testCase := range []struct {
		name           string
		sidecars       []*v1.Container
		expectedRoutes []authproxy.Route
		expectError    bool
	}{
		{
			name: "no sidecars leaves only the processor route",
			expectedRoutes: []authproxy.Route{
				authproxy.LoopbackRoute(abstract.AuthProxyProcessorListenPort, abstract.FunctionContainerHTTPPort),
			},
		},
		{
			name: "sidecar ports are assigned from the band in spec order across containers",
			sidecars: []*v1.Container{
				{Name: "sidecar-a", Ports: []v1.ContainerPort{{Name: "high", ContainerPort: 9000}}},
				{Name: "sidecar-b", Ports: []v1.ContainerPort{{Name: "low", ContainerPort: 8050}}},
			},
			expectedRoutes: []authproxy.Route{
				authproxy.LoopbackRoute(abstract.AuthProxyProcessorListenPort, abstract.FunctionContainerHTTPPort),
				authproxy.LoopbackRoute(abstract.AuthProxySidecarListenPortRangeStart, 9000),
				authproxy.LoopbackRoute(abstract.AuthProxySidecarListenPortRangeStart+1, 8050),
			},
		},
		{
			name: "route order is stable across repeated calls for the same spec",
			sidecars: []*v1.Container{
				{Name: "sidecar-b", Ports: []v1.ContainerPort{{Name: "low", ContainerPort: 8050}}},
				{Name: "sidecar-a", Ports: []v1.ContainerPort{{Name: "high", ContainerPort: 9000}}},
			},
			expectedRoutes: []authproxy.Route{
				authproxy.LoopbackRoute(abstract.AuthProxyProcessorListenPort, abstract.FunctionContainerHTTPPort),
				authproxy.LoopbackRoute(abstract.AuthProxySidecarListenPortRangeStart, 8050),
				authproxy.LoopbackRoute(abstract.AuthProxySidecarListenPortRangeStart+1, 9000),
			},
		},
		{
			name: "a sidecar port inside the reserved band is rejected",
			sidecars: []*v1.Container{
				{Name: "sidecar-a", Ports: []v1.ContainerPort{
					{Name: "reserved", ContainerPort: abstract.AuthProxySidecarListenPortRangeStart},
				}},
			},
			expectError: true,
		},
		{
			name:        "more sidecar ports than the band can hold is rejected",
			sidecars:    []*v1.Container{suite.compileSidecarWithPortCount(abstract.AuthProxySidecarListenPortRangeEnd - abstract.AuthProxySidecarListenPortRangeStart + 2)},
			expectError: true,
		},
	} {
		suite.Run(testCase.name, func() {
			functionInstance := &nuclioio.NuclioFunction{}
			functionInstance.Spec.Sidecars = testCase.sidecars

			// repeated to catch a nondeterministic route order, which would churn the sidecar's --routes
			// argument and roll the deployment on every reconcile
			for range 10 {
				routes, err := suite.client.authProxyRoutes(functionInstance)
				if testCase.expectError {
					suite.Require().Error(err)
					return
				}
				suite.Require().NoError(err)
				suite.Require().Equal(testCase.expectedRoutes, routes)
			}
		})
	}
}

// TestPopulateServiceSpecPorts verifies every published port keeps its client-facing number and targets the
// auth-proxy when function-level authentication is on - the processor's HTTP port included, so the rule is
// the same for the function and its sidecars and reaching the Service cannot bypass authentication.
func (suite *lazyTestSuite) TestPopulateServiceSpecPorts() {
	for _, testCase := range []struct {
		name                string
		functionAuthEnabled bool
		sidecars            []*v1.Container
		expectedPorts       []v1.ServicePort
		expectError         bool
	}{
		{
			name:                "auth off targets every port at the container binding it",
			functionAuthEnabled: false,
			sidecars: []*v1.Container{
				{Name: "sidecar-a", Ports: []v1.ContainerPort{{Name: "port-1", ContainerPort: 8050}}},
			},
			expectedPorts: []v1.ServicePort{
				{
					Name:       abstract.FunctionContainerHTTPPortName,
					Port:       abstract.FunctionContainerHTTPPort,
					TargetPort: intstr.FromInt32(abstract.FunctionContainerHTTPPort),
				},
				{Name: "port-1", Port: 8050, TargetPort: intstr.FromInt32(8050)},
			},
		},
		{
			name:                "auth on repoints the http port and the sidecar ports at the auth-proxy",
			functionAuthEnabled: true,
			sidecars: []*v1.Container{
				{Name: "sidecar-a", Ports: []v1.ContainerPort{
					{Name: "port-1", ContainerPort: 9000},
					{Name: "port-2", ContainerPort: 8050},
				}},
			},
			expectedPorts: []v1.ServicePort{
				{
					Name:       abstract.FunctionContainerHTTPPortName,
					Port:       abstract.FunctionContainerHTTPPort,
					TargetPort: intstr.FromInt32(abstract.AuthProxyProcessorListenPort),
				},
				{Name: "port-1", Port: 9000, TargetPort: intstr.FromInt32(abstract.AuthProxySidecarListenPortRangeStart)},
				{Name: "port-2", Port: 8050, TargetPort: intstr.FromInt32(abstract.AuthProxySidecarListenPortRangeStart + 1)},
			},
		},
		{
			name:                "auth on fails when a sidecar port cannot be fronted",
			functionAuthEnabled: true,
			sidecars: []*v1.Container{
				{Name: "sidecar-a", Ports: []v1.ContainerPort{
					{Name: "reserved", ContainerPort: abstract.AuthProxySidecarListenPortRangeStart},
				}},
			},
			expectError: true,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthEnabled,
						AuthSidecarImage:              "nuclio/auth-proxy:latest",
					},
				},
			})

			functionInstance := suite.compileAuthenticatedFunction()
			functionInstance.Spec.Sidecars = testCase.sidecars

			serviceSpec := &v1.ServiceSpec{}
			err := suite.client.populateServiceSpec(suite.ctx, nil, functionInstance, serviceSpec)
			if testCase.expectError {
				suite.Require().Error(err)
				return
			}
			suite.Require().NoError(err)

			suite.Require().Equal(testCase.expectedPorts, serviceSpec.Ports)

			// the function's spec must never be mutated while rendering the service
			suite.Require().Equal(testCase.sidecars, functionInstance.Spec.Sidecars)
		})
	}
}

// compileAuthenticatedFunction returns a function whose HTTP trigger declares an authentication mode, so
// functionAuthenticationEnabled is gated only by the platform configuration.
func (suite *lazyTestSuite) compileAuthenticatedFunction() *nuclioio.NuclioFunction {
	httpTrigger := functionconfig.GetDefaultHTTPTrigger()
	httpTrigger.Attributes = map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeAPI),
	}

	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"http": httpTrigger,
	}
	return functionInstance
}

func (suite *lazyTestSuite) compileDeploymentSpecWithFunctionContainer() *appsv1.DeploymentSpec {
	return &appsv1.DeploymentSpec{
		Template: v1.PodTemplateSpec{
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{Name: common.FunctionContainerName},
				},
			},
		},
	}
}

func (suite *lazyTestSuite) compileSidecarWithPortCount(portCount int) *v1.Container {
	sidecar := &v1.Container{Name: "sidecar-many-ports"}
	for portIndex := 0; portIndex < portCount; portIndex++ {
		sidecar.Ports = append(sidecar.Ports, v1.ContainerPort{
			Name:          fmt.Sprintf("port-%d", portIndex),
			ContainerPort: int32(20000 + portIndex),
		})
	}
	return sidecar
}

// TestPopulateSupplementaryContainersInjectsAuthProxyWhenGated verifies the auth-proxy sidecar is only
// appended to the pod when function-level authentication is gated on.
func (suite *lazyTestSuite) TestPopulateSupplementaryContainersInjectsAuthProxyWhenGated() {
	for _, testCase := range []struct {
		name                   string
		functionAuthEnabled    bool
		expectAuthProxySidecar bool
	}{
		{name: "not injected when gate is off", functionAuthEnabled: false, expectAuthProxySidecar: false},
		{name: "injected when gate is on", functionAuthEnabled: true, expectAuthProxySidecar: true},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthEnabled,
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
			}
			functionInstance := &nuclioio.NuclioFunction{}
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
				"http": httpTrigger,
			}

			deploymentSpec := &appsv1.DeploymentSpec{
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						Containers: []v1.Container{
							{Name: common.FunctionContainerName},
						},
					},
				},
			}

			suite.Require().NoError(
				suite.client.populateSupplementaryContainers(suite.ctx, functionInstance, deploymentSpec, nil))

			hasAuthProxy := false
			for _, container := range deploymentSpec.Template.Spec.Containers {
				if container.Name == abstract.AuthProxySidecarContainerName {
					hasAuthProxy = true
				}
			}
			suite.Require().Equal(testCase.expectAuthProxySidecar, hasAuthProxy)
		})
	}
}

// TestPopulateDeploymentContainerKeepsHTTPPort verifies the processor keeps declaring - and binding - its own
// HTTP port whether or not the auth-proxy fronts it. The proxy listens on a port of its own, so the processor
// is never displaced.
func (suite *lazyTestSuite) TestPopulateDeploymentContainerKeepsHTTPPort() {
	for _, testCase := range []struct {
		name                string
		functionAuthEnabled bool
		expectHTTPPort      bool
	}{
		{name: "keeps HTTP port when gate is off", functionAuthEnabled: false, expectHTTPPort: true},
		{name: "keeps HTTP port when gate is on", functionAuthEnabled: true, expectHTTPPort: true},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthEnabled,
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
			}
			functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
				"http": httpTrigger,
			}

			functionLabels := suite.client.getFunctionLabels(functionInstance)
			container := &v1.Container{}
			suite.client.populateDeploymentContainer(suite.ctx, functionLabels, functionInstance, container)

			hasHTTPPort := false
			for _, port := range container.Ports {
				if port.Name == abstract.FunctionContainerHTTPPortName {
					hasHTTPPort = true
				}
			}
			suite.Require().Equal(testCase.expectHTTPPort, hasHTTPPort)
		})
	}
}

// TestPopulateDeploymentContainerPortsAreIdempotent verifies the processor's ports are re-derived rather
// than appended to. On update the container comes from the existing deployment, so a container already
// carrying the ports of a previous render must come out with exactly the ports that apply now - otherwise
// the metrics port accumulates and the pod spec is rejected for a duplicate port name.
func (suite *lazyTestSuite) TestPopulateDeploymentContainerPortsAreIdempotent() {
	for _, testCase := range []struct {
		name                string
		functionAuthEnabled bool
		expectedPorts       []v1.ContainerPort
	}{
		{
			name:                "auth off keeps the http port and one metrics port",
			functionAuthEnabled: false,
			expectedPorts: []v1.ContainerPort{
				{Name: abstract.FunctionContainerHTTPPortName, ContainerPort: abstract.FunctionContainerHTTPPort, Protocol: v1.ProtocolTCP},
				{Name: abstract.FunctionContainerMetricPortName, ContainerPort: abstract.FunctionContainerMetricPort, Protocol: v1.ProtocolTCP},
			},
		},
		{
			name:                "auth on keeps the http port and one metrics port",
			functionAuthEnabled: true,
			expectedPorts: []v1.ContainerPort{
				{Name: abstract.FunctionContainerHTTPPortName, ContainerPort: abstract.FunctionContainerHTTPPort, Protocol: v1.ProtocolTCP},
				{Name: abstract.FunctionContainerMetricPortName, ContainerPort: abstract.FunctionContainerMetricPort, Protocol: v1.ProtocolTCP},
			},
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthEnabled,
					},
					Metrics: platformconfig.Metrics{
						Sinks:     map[string]platformconfig.MetricSink{"pp": {Kind: "prometheusPull"}},
						Functions: []string{"pp"},
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBrowser),
			}
			functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
				"http": httpTrigger,
			}
			functionLabels := suite.client.getFunctionLabels(functionInstance)

			// stand in for the container read back from an existing deployment rendered before auth was on
			container := &v1.Container{
				Ports: []v1.ContainerPort{
					{Name: abstract.FunctionContainerHTTPPortName, ContainerPort: abstract.FunctionContainerHTTPPort, Protocol: v1.ProtocolTCP},
					{Name: abstract.FunctionContainerMetricPortName, ContainerPort: abstract.FunctionContainerMetricPort, Protocol: v1.ProtocolTCP},
				},
			}

			// reconciling repeatedly must converge on the same ports
			for range 3 {
				suite.client.populateDeploymentContainer(suite.ctx, functionLabels, functionInstance, container)
				suite.Require().Equal(testCase.expectedPorts, container.Ports)
			}
		})
	}
}

// TestPopulateConfigMapKeepsHTTPTriggerURL verifies the processor's HTTP trigger is written through
// untouched with the gate on: the auth-proxy takes a port of its own, so the processor is never moved off
// the address it would otherwise listen on.
func (suite *lazyTestSuite) TestPopulateConfigMapKeepsHTTPTriggerURL() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			Authentication: &platformconfig.Authentication{
				FunctionAuthenticationEnabled: true,
			},
		},
	})

	httpTrigger := functionconfig.GetDefaultHTTPTrigger()
	httpTrigger.Attributes = map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
	}
	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"http": httpTrigger,
	}

	functionLabels := suite.client.getFunctionLabels(functionInstance)
	configMap := &v1.ConfigMap{}
	suite.Require().NoError(suite.client.populateConfigMap(functionLabels, functionInstance, configMap))

	reader, err := processorconfig.NewReader()
	suite.Require().NoError(err)

	var writtenConfiguration processor.Configuration
	suite.Require().NoError(reader.Read(strings.NewReader(configMap.Data["processor.yaml"]), &writtenConfiguration))
	suite.Require().Empty(writtenConfiguration.Config.Spec.Triggers["http"].URL)
}

// TestPopulateServiceSpecKeepsTargetPortWhileServedByDLX verifies a scaled-to-zero function's http port is
// not repointed at the auth-proxy: the Service selector points at the DLX pods, which listen on the
// function's own HTTP port only, so a repointed TargetPort would black-hole the request meant to scale the
// function back up.
func (suite *lazyTestSuite) TestPopulateServiceSpecKeepsTargetPortWhileServedByDLX() {
	for _, testCase := range []struct {
		name               string
		functionState      functionconfig.FunctionState
		expectedTargetPort int32
	}{
		{
			name:               "ready function targets the auth-proxy",
			functionState:      functionconfig.FunctionStateReady,
			expectedTargetPort: abstract.AuthProxyProcessorListenPort,
		},
		{
			name:               "scaled to zero targets the DLX",
			functionState:      functionconfig.FunctionStateScaledToZero,
			expectedTargetPort: abstract.FunctionContainerHTTPPort,
		},
		{
			name:               "scaling to zero targets the DLX",
			functionState:      functionconfig.FunctionStateWaitingForScaleResourcesToZero,
			expectedTargetPort: abstract.FunctionContainerHTTPPort,
		},
		{
			name:               "scaling from zero targets the DLX",
			functionState:      functionconfig.FunctionStateWaitingForScaleResourcesFromZero,
			expectedTargetPort: abstract.FunctionContainerHTTPPort,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: true,
						AuthSidecarImage:              "nuclio/auth-proxy:latest",
					},
				},
			})

			functionInstance := suite.compileAuthenticatedFunction()
			functionInstance.Status.State = testCase.functionState

			// stand in for the service read back on update, rendered while the function was ready
			serviceSpec := &v1.ServiceSpec{
				Ports: []v1.ServicePort{
					{
						Name:       abstract.FunctionContainerHTTPPortName,
						Port:       abstract.FunctionContainerHTTPPort,
						NodePort:   30000,
						TargetPort: intstr.FromInt32(abstract.AuthProxyProcessorListenPort),
					},
				},
			}
			suite.Require().NoError(
				suite.client.populateServiceSpec(suite.ctx, nil, functionInstance, serviceSpec))

			suite.Require().Equal(intstr.FromInt32(testCase.expectedTargetPort), serviceSpec.Ports[0].TargetPort)
		})
	}
}

// TestPopulateDeploymentContainerReadinessProbePort verifies readiness is probed through the auth-proxy when
// one fronts the function, so the pod turns ready only once both the proxy and the processor serve. Liveness
// stays direct on the health-check port, so a proxy fault never restarts the function container.
func (suite *lazyTestSuite) TestPopulateDeploymentContainerReadinessProbePort() {
	for _, testCase := range []struct {
		name                       string
		functionAuthEnabled        bool
		expectedReadinessProbePort int32
	}{
		{
			name:                       "auth off probes the processor directly",
			functionAuthEnabled:        false,
			expectedReadinessProbePort: abstract.FunctionContainerHTTPPort,
		},
		{
			name:                       "auth on probes through the auth-proxy",
			functionAuthEnabled:        true,
			expectedReadinessProbePort: abstract.AuthProxyProcessorListenPort,
		},
	} {
		suite.Run(testCase.name, func() {
			suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
				platformConfiguration: &platformconfig.Config{
					Authentication: &platformconfig.Authentication{
						FunctionAuthenticationEnabled: testCase.functionAuthEnabled,
					},
				},
			})

			httpTrigger := functionconfig.GetDefaultHTTPTrigger()
			httpTrigger.Attributes = map[string]interface{}{
				auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBrowser),
			}
			functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
			functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
				"http": httpTrigger,
			}

			container := &v1.Container{}
			suite.client.populateDeploymentContainer(suite.ctx,
				suite.client.getFunctionLabels(functionInstance),
				functionInstance,
				container)

			suite.Require().Equal(intstr.FromInt32(testCase.expectedReadinessProbePort),
				container.ReadinessProbe.HTTPGet.Port)
			suite.Require().Equal(intstr.FromInt32(abstract.FunctionContainerHealthCheckHTTPPort),
				container.LivenessProbe.HTTPGet.Port)
		})
	}
}

func (suite *lazyTestSuite) TestTriggerDefinedMultipleIngresses() {
	ingressMeta := metav1.ObjectMeta{}
	ingressSpec := networkingv1.IngressSpec{}

	annotations := map[string]string{
		"a1": "v1",
		"a2": "v2",
	}

	// function instance has no triggers
	functionInstance := nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Namespace = "func-namespace"
	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"mh": {
			Kind:        "http",
			Annotations: annotations,
			Attributes: map[string]interface{}{
				"ingresses": map[string]interface{}{
					"1": map[string]interface{}{
						"host": "host1",
						"paths": []string{
							"constant-value-1",
						},
					},
					"2": map[string]interface{}{
						"host": "host2",
						"paths": []string{
							"constant-value-2",
							"/{{.Namespace}}/{{.Name}}/{{.Version}}/wat",
						},
					},
					"3": map[string]interface{}{
						"host": "host3",
						"paths": []string{
							"{{.Name}}/{{.Version}}",
						},
					},
					"4": map[string]interface{}{
						"host": "host4",
						"paths": []string{
							"constant-value-3",
							"/constant-value-4",
						},
					},
				},
			},
		},
	}

	// get labels
	labels := map[string]string{
		common.NuclioLabelKeyFunctionVersion: "latest",
	}

	err := suite.client.populateIngressConfig(suite.ctx,
		labels,
		&functionInstance,
		&ingressMeta,
		&ingressSpec)

	// verify annotations
	suite.Require().Equal(annotations, ingressMeta.Annotations)

	suite.Require().NoError(err)
	suite.Require().Len(ingressSpec.Rules, 4)

	// get first host - expect single path
	rule := suite.getIngressRuleByHost(ingressSpec.Rules, "host1")
	suite.Require().Equal("/constant-value-1", rule.HTTP.Paths[0].Path)

	// get second host - expect constant and formatted path
	rule = suite.getIngressRuleByHost(ingressSpec.Rules, "host2")
	suite.Require().Equal("/constant-value-2", rule.HTTP.Paths[0].Path)
	suite.Require().Equal("/func-namespace/func-name/latest/wat", rule.HTTP.Paths[1].Path)

	// get third host - expect single formatted path
	rule = suite.getIngressRuleByHost(ingressSpec.Rules, "host3")
	suite.Require().Equal("/func-name/latest", rule.HTTP.Paths[0].Path)

	// get fourth host - expect two constants
	rule = suite.getIngressRuleByHost(ingressSpec.Rules, "host4")
	suite.Require().Equal("/constant-value-3", rule.HTTP.Paths[0].Path)
	suite.Require().Equal("/constant-value-4", rule.HTTP.Paths[1].Path)
}

func (suite *lazyTestSuite) TestPlatformServicePorts() {

	// configuration with no ports
	servicePorts := suite.client.getServicePortsFromPlatform(&platformconfig.Config{})
	suite.Require().Len(servicePorts, 0)

	// configuration with prometheus pull
	servicePorts = suite.client.getServicePortsFromPlatform(&platformconfig.Config{
		Metrics: platformconfig.Metrics{
			Sinks: map[string]platformconfig.MetricSink{
				"pp": {
					Kind: "prometheusPull",
				},
			},
			Functions: []string{"pp"},
		},
	})
	suite.Require().Len(servicePorts, 1)
	suite.Require().Equal(servicePorts[0].Name, abstract.FunctionContainerMetricPortName)
	suite.Require().Equal(servicePorts[0].Port, int32(abstract.FunctionContainerMetricPort))

	// ensure metric port
	toServicePorts := suite.client.ensureServicePortsExist([]v1.ServicePort{
		{
			Name:     abstract.FunctionContainerHTTPPortName,
			Port:     int32(abstract.FunctionContainerHTTPPort),
			NodePort: 12345,
		},
	}, []v1.ServicePort{
		{
			Name: abstract.FunctionContainerMetricPortName,
			Port: int32(abstract.FunctionContainerMetricPort),
		},
	})

	// should be added
	suite.Require().Len(toServicePorts, 2)

	toServicePorts = suite.client.ensureServicePortsExist([]v1.ServicePort{
		{
			Name:     abstract.FunctionContainerHTTPPortName,
			Port:     int32(abstract.FunctionContainerHTTPPort),
			NodePort: 12345,
		},
	}, []v1.ServicePort{
		{
			Name: abstract.FunctionContainerMetricPortName,
			Port: int32(abstract.FunctionContainerMetricPort),
		},
	})

	// should not be added
	suite.Require().Len(toServicePorts, 2)
}

func (suite *lazyTestSuite) TestEnrichDeploymentFromPlatformConfiguration() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			FunctionAugmentedConfigs: []platformconfig.LabelSelectorAndConfig{
				{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							common.NuclioLabelKeyClass: "function",
						},
					},
					FunctionConfig: functionconfig.Config{},
					Kubernetes:     platformconfig.Kubernetes{},
				},
				{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							common.NuclioLabelKeyClass: "function",
						},
					},
					FunctionConfig: functionconfig.Config{},
					Kubernetes: platformconfig.Kubernetes{
						Deployment: &appsv1.Deployment{
							Spec: appsv1.DeploymentSpec{
								Paused: true,
							},
						},
					},
				},
				{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							common.NuclioLabelKeyClass: "notfunction",
						},
					},
					FunctionConfig: functionconfig.Config{},
					Kubernetes: platformconfig.Kubernetes{
						Deployment: &appsv1.Deployment{
							Spec: appsv1.DeploymentSpec{
								Template: v1.PodTemplateSpec{
									Spec: v1.PodSpec{
										ServiceAccountName: "pleasedont",
									},
								},
							},
						},
					},
				},
				{
					LabelSelector:  metav1.LabelSelector{},
					FunctionConfig: functionconfig.Config{},
					Kubernetes: platformconfig.Kubernetes{
						Deployment: &appsv1.Deployment{
							Spec: appsv1.DeploymentSpec{
								Strategy: appsv1.DeploymentStrategy{
									Type:          appsv1.RecreateDeploymentStrategyType,
									RollingUpdate: nil,
								},
							},
						},
					},
				},
			},
		},
	})

	functionInstance := nuclioio.NuclioFunction{}
	functionInstance.Name = "func-name"
	functionInstance.Namespace = "func-namespace"
	functionInstance.Labels = map[string]string{
		common.NuclioLabelKeyClass: "function",
	}

	deployment := appsv1.Deployment{}
	err := suite.client.enrichDeploymentFromPlatformConfiguration(&functionInstance,
		&deployment,
		updateDeploymentResourceMethod)
	suite.Require().NoError(err)
	suite.Require().Equal(deployment.Spec.Strategy.Type, appsv1.RecreateDeploymentStrategyType)
	suite.Require().Equal(deployment.Spec.Template.Spec.ServiceAccountName, "")
	suite.Require().True(deployment.Spec.Paused)
}

func (suite *lazyTestSuite) TestEnrichProbesInPopulateDeploymentContainer() {
	// Prepare
	for _, testCase := range []struct {
		name             string
		functionInstance *nuclioio.NuclioFunction
	}{
		{
			name:             "test-enrich-probes-function",
			functionInstance: suite.getFunctionInstanceWithDefaultProbes("test-enrich-probes-function"),
		}, {
			// Test backward compatibility for functions created with controller versions < v1.14.5, where probes are nil.
			// After an upgrade, the new controller will access these fields.
			name:             "test-empty-probes-function",
			functionInstance: &nuclioio.NuclioFunction{},
		},
	} {
		suite.Run(testCase.name, func() {
			testFunctionLabels := suite.client.getFunctionLabels(testCase.functionInstance)
			testContainer := &v1.Container{}

			// Populate the container with configuration from the function instance
			suite.client.populateDeploymentContainer(suite.ctx, testFunctionLabels, testCase.functionInstance, testContainer)

			// Verify readinessProbe is populated with default values
			suite.Require().Equal(testContainer.ReadinessProbe.InitialDelaySeconds, platformconfig.DefaultReadinessProbeConfiguration.InitialDelaySeconds)
			suite.Require().Equal(testContainer.ReadinessProbe.TimeoutSeconds, platformconfig.DefaultReadinessProbeConfiguration.TimeoutSeconds)
			suite.Require().Equal(testContainer.ReadinessProbe.PeriodSeconds, platformconfig.DefaultReadinessProbeConfiguration.PeriodSeconds)
			suite.Require().Equal(testContainer.ReadinessProbe.FailureThreshold, platformconfig.DefaultReadinessProbeConfiguration.FailureThreshold)

			// Verify LivenessProbe is populated with default values
			suite.Require().Equal(testContainer.LivenessProbe.InitialDelaySeconds, platformconfig.DefaultLivenessProbeConfiguration.InitialDelaySeconds)
			suite.Require().Equal(testContainer.LivenessProbe.TimeoutSeconds, platformconfig.DefaultLivenessProbeConfiguration.TimeoutSeconds)
			suite.Require().Equal(testContainer.LivenessProbe.PeriodSeconds, platformconfig.DefaultLivenessProbeConfiguration.PeriodSeconds)
			suite.Require().Equal(testContainer.LivenessProbe.FailureThreshold, platformconfig.DefaultLivenessProbeConfiguration.FailureThreshold)
		})
	}
}

func (suite *lazyTestSuite) TestFastFailOnAutoScalerEvents() {
	namespace := "some-namespace"
	podName := "my-pod"

	for _, testCase := range []struct {
		name          string
		event         v1.Event
		expectedError bool
	}{
		{
			name: "PodScalingUp",
			event: v1.Event{
				ObjectMeta: metav1.ObjectMeta{
					Name: "PodScalingUpEvent",
				},
				InvolvedObject: v1.ObjectReference{
					Name: podName,
				},
				Source: v1.EventSource{
					Component: "cluster-autoscaler",
				},
				Reason: "TriggeredScaleUp",
			},
			expectedError: false,
		},
		{
			name: "PodScalingDown",
			event: v1.Event{
				ObjectMeta: metav1.ObjectMeta{
					Name: "PodScalingDownEvent",
				},
				InvolvedObject: v1.ObjectReference{
					Name: podName,
				},
				Source: v1.EventSource{
					Component: "cluster-autoscaler",
				},
				Reason: "ScaleDown",
			},
			expectedError: true,
		},
	} {
		suite.Run(testCase.name, func() {

			pod := v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              podName,
					Namespace:         namespace,
					CreationTimestamp: metav1.Now(),
				},
				Status: v1.PodStatus{
					Phase: v1.PodPending,
					Conditions: []v1.PodCondition{
						{
							Reason: "Unschedulable",
						},
					},
				},
			}
			podsList := v1.PodList{
				Items: []v1.Pod{pod},
			}

			_, err := suite.kubeClientSet.CoreV1().Events(namespace).Create(suite.ctx, &testCase.event, metav1.CreateOptions{})
			suite.Require().NoError(err)

			// call resolveFailFast
			_, err = suite.client.resolveFailFast(suite.ctx, &podsList, time.Now())
			if testCase.expectedError {
				suite.Require().Error(err)
			} else {
				suite.Require().NoError(err)
			}

			err = suite.kubeClientSet.CoreV1().Events(namespace).Delete(suite.ctx, testCase.event.Name, metav1.DeleteOptions{})
			suite.Require().NoError(err)
		})
	}
}

func (suite *lazyTestSuite) TestFastFailOnSidecarCrashLoop() {
	running := v1.ContainerState{Running: &v1.ContainerStateRunning{}}
	crashLooping := v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}

	for _, testCase := range []struct {
		name                    string
		containerStatuses       []v1.ContainerStatus
		expectedFailedContainer string
	}{
		{
			// kubernetes sorts container statuses by name, so the injected auth-proxy comes first
			name: "WithAuthProxy",
			containerStatuses: []v1.ContainerStatus{
				{Name: abstract.AuthProxySidecarContainerName, State: running},
				{Name: "func-test1-sidecar", State: crashLooping},
				{Name: "nuclio", State: running},
			},
			expectedFailedContainer: "func-test1-sidecar",
		},
		{
			name: "WithoutAuthProxy",
			containerStatuses: []v1.ContainerStatus{
				{Name: "func-test1-sidecar", State: crashLooping},
				{Name: "nuclio", State: running},
			},
			expectedFailedContainer: "func-test1-sidecar",
		},
		{
			name: "AllContainersRunning",
			containerStatuses: []v1.ContainerStatus{
				{Name: abstract.AuthProxySidecarContainerName, State: running},
				{Name: "func-test1-sidecar", State: running},
				{Name: "nuclio", State: running},
			},
		},
	} {
		suite.Run(testCase.name, func() {
			podsList := v1.PodList{
				Items: []v1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "nuclio-project1-func-test1",
							CreationTimestamp: metav1.Now(),
						},
						Status: v1.PodStatus{
							Phase:             v1.PodRunning,
							ContainerStatuses: testCase.containerStatuses,
						},
					},
				},
			}

			functionState, err := suite.client.resolveFailFast(suite.ctx, &podsList, time.Now())
			if testCase.expectedFailedContainer == "" {
				suite.Require().NoError(err)
				suite.Require().Empty(functionState)
				return
			}
			suite.Require().Error(err)
			suite.Require().ErrorContains(err, testCase.expectedFailedContainer, "expected error to contain the name of the crashing sidecar")
			suite.Require().Equal(functionconfig.FunctionStateUnhealthy, functionState)
		})
	}
}

func (suite *lazyTestSuite) TestResolveAutoScaleMetricSpec() {

	resourceTargetValue := 60
	externalTargetValue := 100
	podTargetValue := *apiresource.NewQuantity(
		200,
		apiresource.DecimalSI,
	)

	functionInstance := &nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "func-name",
			Namespace: "func-namespace",
		},
		Spec: functionconfig.Spec{
			AutoScaleMetrics: []functionconfig.AutoScaleMetric{
				{
					ScaleResource: functionconfig.ScaleResource{
						MetricName: string(v1.ResourceMemory),
						Threshold:  resourceTargetValue,
					},
					SourceType:  autosv2.ResourceMetricSourceType,
					DisplayType: functionconfig.AutoScaleMetricTypePercentage,
				},
				{
					ScaleResource: functionconfig.ScaleResource{
						MetricName: "custom-metric",
						Threshold:  externalTargetValue,
					},
					SourceType:  autosv2.ExternalMetricSourceType,
					DisplayType: functionconfig.AutoScaleMetricTypeInt,
				},
			},
			CustomScalingMetricSpecs: []autosv2.MetricSpec{
				{
					Pods: &autosv2.PodsMetricSource{
						Metric: autosv2.MetricIdentifier{
							Name: "another-custom-metric",
						},
						Target: autosv2.MetricTarget{
							Type:         autosv2.AverageValueMetricType,
							AverageValue: &podTargetValue,
						},
					},
				},
			},
		},
	}
	resolvedMetricSpec, err := suite.client.resolveMetricSpecs(functionInstance)
	suite.Require().NoError(err)
	suite.Require().Equal(len(resolvedMetricSpec), 3)

	externalQuantity, err := apiresource.ParseQuantity(strconv.Itoa(externalTargetValue))
	suite.Require().NoError(err)

	for _, metricSpec := range resolvedMetricSpec {
		switch metricSpec.Type {
		case autosv2.ResourceMetricSourceType:

			// TargetAverageUtilization
			suite.Require().Equal(*metricSpec.Resource.Target.AverageUtilization, int32(resourceTargetValue))

		case autosv2.ExternalMetricSourceType:
			suite.Require().True(metricSpec.External.Target.Value.Equal(externalQuantity))

		case autosv2.PodsMetricSourceType:
			suite.Require().True(metricSpec.Pods.Target.AverageValue.Equal(podTargetValue))
		}
	}
}

// TestCronTriggerExecFormNoShellInjection is the regression test for GHSA-v5px-423j-pf7p.
// It exercises the cron-trigger CronJob spec generation and asserts that the resulting
// container runs `curl` directly (exec form) with user-supplied header keys/values and
// event body passed as discrete argv entries — never as parts of a shell command.
func (suite *lazyTestSuite) TestCronTriggerExecFormNoShellInjection() {
	for _, testCase := range []struct {
		name             string
		headers          map[string]interface{}
		body             string
		assertions       func(args []string)
		assertNoDataFlag bool
	}{
		{
			name: "header_key_with_quote_does_not_break_shell",

			// the advisory's Path-A payload: a header key containing `"` and shell
			// metacharacters. In exec form, this entire string is one argv entry of
			// curl after `--header`; the shell never sees it.
			headers: map[string]interface{}{
				`X-Inject"; echo PWNED; echo "`: "marker",
			},
			assertions: func(args []string) {
				suite.Require().Contains(args,
					`X-Inject"; echo PWNED; echo "`+`: marker`,
					"header key+value should appear as a single literal argv entry")
			},
		},
		{
			name: "body_with_command_substitution_is_literal",

			// the advisory's Path-B payload: `$()` survived strconv.Quote and was
			// expanded by /bin/sh. In exec form, no shell sees it.
			body: "$(id)",
			assertions: func(args []string) {
				suite.Require().Contains(args, "$(id)",
					"body should appear as a literal argv entry")
				suite.Require().Contains(args, "--data-raw",
					"body should be passed via --data-raw, not --data")
				suite.Require().NotContains(args, "--data",
					"--data interprets leading '@' as file-load; must use --data-raw")
			},
		},
		{
			name: "body_starting_with_at_is_not_file_load",

			// curl `--data` treats a body starting with `@` as "load from file" —
			// using `--data-raw` removes that primitive.
			body: "@/etc/passwd",
			assertions: func(args []string) {
				suite.Require().Contains(args, "@/etc/passwd",
					"body should appear literally; --data-raw must prevent file load")
				suite.Require().Contains(args, "--data-raw")
				suite.Require().NotContains(args, "--data")
			},
		},
		{
			name:             "empty_body_omits_data_flag",
			body:             "",
			assertNoDataFlag: true,
			assertions: func(args []string) {
				suite.Require().NotContains(args, "--data-raw")
				suite.Require().NotContains(args, "--data")
			},
		},
		{
			name: "json_body_is_compacted",
			body: "{\n  \"a\": 1,\n  \"b\": 2\n}",
			assertions: func(args []string) {
				suite.Require().Contains(args, `{"a":1,"b":2}`,
					"valid JSON body should be compacted before being passed to curl")
			},
		},
		{
			name: "non_json_body_passed_through_unchanged",
			body: "not json",
			assertions: func(args []string) {
				suite.Require().Contains(args, "not json",
					"non-JSON body should be passed through unchanged")
			},
		},
		{
			name: "headers_sorted_for_deterministic_order",

			// use a custom prefix so the default X-Nuclio-* headers don't sneak into
			// the order assertion
			headers: map[string]interface{}{
				"Q-Zeta":  "z",
				"Q-Alpha": "a",
				"Q-Mu":    "m",
			},
			assertions: func(args []string) {
				userHeaderArgs := suite.collectHeaderArgs(args, "Q-")
				suite.Require().Equal([]string{
					"Q-Alpha: a",
					"Q-Mu: m",
					"Q-Zeta: z",
				}, userHeaderArgs, "user-supplied headers must be sorted by key")
			},
		},
	} {
		suite.Run(testCase.name, func() {
			suite.setKubeCronTriggerMode()

			triggerAttributes := map[string]interface{}{
				"schedule": "*/1 * * * *",
				"event": map[string]interface{}{
					"headers": testCase.headers,
					"body":    testCase.body,
				},
			}
			cronJob := suite.deployFunctionWithCronTrigger("test-func", triggerAttributes)

			container := cronJob.Spec.JobTemplate.Spec.Template.Spec.Containers[0]

			// the exec-form invariant: no shell anywhere.
			suite.Require().Equal([]string{"curl"}, container.Command,
				"container must invoke curl directly, never /bin/sh")
			suite.Require().NotContains(container.Args, "/bin/sh",
				"args must not contain /bin/sh — that's the vulnerability")
			suite.Require().NotContains(container.Args, "-c",
				"args must not contain -c — that's the shell-evaluation flag")

			// default headers always emitted
			suite.Require().Contains(container.Args, "X-Nuclio-Invoke-Trigger: cron")
			suite.Require().Contains(container.Args, "X-Nuclio-Target: test-func")

			testCase.assertions(container.Args)
		})
	}
}

// TestCronTriggerWithFunctionAuthenticationNoneMode verifies that a function whose HTTP trigger declares none mode
// is left unchanged: none is outside FunctionLevelAuthenticationModes, so functionAuthenticationEnabled returns false.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationNoneMode() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-none", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeNone),
	})

	pod := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec
	container := pod.Containers[0]

	suite.Require().NotContains(container.Args, "--variable", "none mode must not inject auth args")
	suite.Require().NotContains(container.Args, "--expand-header")
	suite.Require().Empty(pod.ServiceAccountName)
	suite.Require().Nil(pod.AutomountServiceAccountToken)
	suite.Require().Empty(container.Env)
}

// TestCronTriggerWithFunctionAuthenticationAPIMode verifies that the CronJob pod carries the Nuclio service account's
// token as a bearer token, so the auth-url accepts it.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationAPIMode() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-api", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeAPI),
	})
	function.Status.EnrichedServiceAccount = "my-function-sa"

	pod := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec
	container := pod.Containers[0]

	// SA is the platform's default cron trigger SA (from the platform config), not the function's, and
	// automount must be set so the token lands at DefaultTokenPath.
	suite.Require().Equal("nuclio", pod.ServiceAccountName)
	suite.Require().NotNil(pod.AutomountServiceAccountToken)
	suite.Require().True(*pod.AutomountServiceAccountToken)

	// curl args: --variable reads the token file, --expand-header injects it as a bearer,
	// --header carries the authenticator-kind hint.
	suite.Require().Contains(container.Args, "--variable")
	suite.Require().Contains(container.Args, "token@"+serviceaccounttoken.DefaultTokenPath)
	suite.Require().Contains(container.Args, "--expand-header")
	suite.Require().Contains(container.Args,
		headers.AuthorizationHeader+": "+authutils.BearerPrefix+"{{token:trim}}")
	suite.Require().Contains(container.Args, "--header")
	suite.Require().Contains(container.Args, headers.IguazioAuthenticatorKind+": sa")
}

// TestCronTriggerWithFunctionAuthenticationBrowserMode verifies that browser mode is enriched like api mode: both
// validate the bearer token through the same auth-url flow, and only differ in how a failed check is rejected.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationBrowserMode() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-browser", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBrowser),
	})

	pod := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec
	container := pod.Containers[0]

	suite.Require().Equal("nuclio", pod.ServiceAccountName)
	suite.Require().NotNil(pod.AutomountServiceAccountToken)
	suite.Require().True(*pod.AutomountServiceAccountToken)
	suite.Require().Contains(container.Args, "token@"+serviceaccounttoken.DefaultTokenPath)
	suite.Require().Contains(container.Args,
		headers.AuthorizationHeader+": "+authutils.BearerPrefix+"{{token:trim}}")
	suite.Require().Contains(container.Args, headers.IguazioAuthenticatorKind+": sa")
}

// TestCronTriggerWithFunctionAuthenticationExternalMode verifies that an external function's CronJob is left
// without authentication enrichment (the dashboard rejects such a trigger at deploy).
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationExternalMode() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-external", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeExternal),
		auth.AttributeAuthentication: map[string]interface{}{
			auth.AttributeExternal: map[string]interface{}{auth.AttributeIssuer: "my-issuer"},
		},
	})

	pod := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec
	container := pod.Containers[0]

	suite.Require().NotContains(container.Args, "--expand-header")
	suite.Require().Empty(pod.ServiceAccountName)
	suite.Require().Nil(pod.AutomountServiceAccountToken)
	suite.Require().Empty(container.Env)
}

// TestCronTriggerWithFunctionAuthenticationBasicAuthPlaintextPassword verifies that basicAuth credentials are passed
// to curl through env vars, with a plaintext password kept as a literal env value.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationBasicAuthPlaintextPassword() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-basic-plain", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
		"authentication": map[string]interface{}{
			"basicAuth": map[string]interface{}{"username": "test-user", "password": "plain-pass"},
		},
	})

	container := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec.Containers[0]

	// curl args: import env vars and pass them via --expand-user.
	suite.Require().Contains(container.Args, "--variable")
	suite.Require().Contains(container.Args, "%NUCLIO_CRON_TRIGGER_BASIC_AUTH_USERNAME")
	suite.Require().Contains(container.Args, "%NUCLIO_CRON_TRIGGER_BASIC_AUTH_PASSWORD")
	suite.Require().Contains(container.Args, "--expand-user")
	suite.Require().Contains(container.Args,
		"{{NUCLIO_CRON_TRIGGER_BASIC_AUTH_USERNAME}}:{{NUCLIO_CRON_TRIGGER_BASIC_AUTH_PASSWORD}}")

	// username is always a literal; password is plaintext here.
	usernameEnv := suite.getEnvVarByName(container.Env, "NUCLIO_CRON_TRIGGER_BASIC_AUTH_USERNAME")
	suite.Require().Equal("test-user", usernameEnv.Value)
	passwordEnv := suite.getEnvVarByName(container.Env, "NUCLIO_CRON_TRIGGER_BASIC_AUTH_PASSWORD")
	suite.Require().Equal("plain-pass", passwordEnv.Value)
	suite.Require().Nil(passwordEnv.ValueFrom)
}

// TestCronTriggerWithFunctionAuthenticationBasicAuthScrubbedPassword verifies that a scrubbed basicAuth password is
// read from the function's Secret through a secretKeyRef, never exposing the plaintext in the pod spec.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationBasicAuthScrubbedPassword() {
	const passwordRef = functionconfig.ReferencePrefix + "/spec/triggers/http/attributes/authentication/basicauth/password"
	scrubber := functionconfig.NewScrubber(suite.logger, nil, nil)

	// The scrubber stores the real password in the function's dedicated Secret and replaces the
	// spec value with a "$ref:..." placeholder.
	functionSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nuclio-cron-basic-ref",
			Namespace: "default",
			Labels:    map[string]string{common.NuclioResourceLabelKeyFunctionName: "cron-basic-ref"},

			// getFunctionSecretName selects the secret with the most recent CreationTimestamp;
			// the fake clientset does not set it automatically, so we must set it explicitly.
			CreationTimestamp: metav1.Now(),
		},
		Data: map[string][]byte{
			scrubber.EncodeSecretKey(passwordRef): []byte("s3cret"),
		},
	}
	_, err := suite.kubeClientSet.CoreV1().Secrets("default").Create(suite.ctx, functionSecret, metav1.CreateOptions{})
	suite.Require().NoError(err)

	function := suite.newFunctionWithHTTPAndCronTriggers("cron-basic-ref", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
		"authentication": map[string]interface{}{
			"basicAuth": map[string]interface{}{"username": "ref-user", "password": passwordRef},
		},
	})

	container := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec.Containers[0]

	// Password env var must use a secretKeyRef referencing the function secret.
	passwordEnv := suite.getEnvVarByName(container.Env, "NUCLIO_CRON_TRIGGER_BASIC_AUTH_PASSWORD")
	suite.Require().Empty(passwordEnv.Value, "password must not be stored as a plaintext env value")
	suite.Require().NotNil(passwordEnv.ValueFrom)
	suite.Require().NotNil(passwordEnv.ValueFrom.SecretKeyRef)
	suite.Require().Equal("nuclio-cron-basic-ref", passwordEnv.ValueFrom.SecretKeyRef.Name)
	suite.Require().Equal(scrubber.EncodeSecretKey(passwordRef), passwordEnv.ValueFrom.SecretKeyRef.Key)

	// Username is always a plaintext literal.
	usernameEnv := suite.getEnvVarByName(container.Env, "NUCLIO_CRON_TRIGGER_BASIC_AUTH_USERNAME")
	suite.Require().Equal("ref-user", usernameEnv.Value)
}

// TestCronTriggerWithFunctionAuthenticationExplicitServiceAccount verifies that the CronJob pod runs as the
// service account set on the cron trigger's serviceAccount attribute.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationExplicitServiceAccount() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-explicit-sa", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeAPI),
	})
	function.Spec.Triggers["cron"].Attributes["serviceAccount"] = "my-cron-sa"

	pod := suite.createFunctionCronJob(function).Spec.JobTemplate.Spec.Template.Spec

	suite.Require().Equal("my-cron-sa", pod.ServiceAccountName)
	suite.Require().NotNil(pod.AutomountServiceAccountToken)
	suite.Require().True(*pod.AutomountServiceAccountToken)
}

// TestCronTriggerWithFunctionAuthenticationFallsBackToDefaultServiceAccount verifies that a cron trigger without
// a service account (a function deployed before the service account was enriched on deployment) runs as the
// platform's default cron trigger service account.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationFallsBackToDefaultServiceAccount() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-default-sa", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeAPI),
	})
	delete(function.Spec.Triggers["cron"].Attributes, "serviceAccount")

	suite.setKubeCronTriggerModeWithFunctionAuth()
	suite.client.platformConfigurationProvider.GetPlatformConfiguration().Kube.DefaultCronTriggerServiceAccount = "nuclio-cron"

	resources, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().NoError(err)
	cronJobs, err := resources.CronJobs()
	suite.Require().NoError(err)
	suite.Require().Len(cronJobs, 1)

	pod := cronJobs[0].Spec.JobTemplate.Spec.Template.Spec
	suite.Require().Equal("nuclio-cron", pod.ServiceAccountName)
	suite.Require().NotNil(pod.AutomountServiceAccountToken)
	suite.Require().True(*pod.AutomountServiceAccountToken)
}

// TestCronTriggerWithFunctionAuthenticationForbiddenDefaultServiceAccount verifies that the platform's default cron
// trigger service account, enriched into a cron trigger without one, is validated like an explicit one.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationForbiddenDefaultServiceAccount() {
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-forbidden-default-sa", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeAPI),
	})
	delete(function.Spec.Triggers["cron"].Attributes, "serviceAccount")

	suite.setKubeCronTriggerModeWithFunctionAuth()
	kubeConfig := &suite.client.platformConfigurationProvider.GetPlatformConfiguration().Kube
	kubeConfig.DefaultCronTriggerServiceAccount = "nuclio-cron"
	kubeConfig.DefaultForbiddenServiceAccounts = []string{"nuclio-cron"}

	_, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().Error(err)
	suite.Require().Contains(errors.GetErrorStackString(err, -1), "Service account nuclio-cron is forbidden")
}

// TestCronTriggerWithFunctionAuthenticationBasicAuthFailsOnInvalidConfig verifies that basicAuth mode fails the
// reconcile, instead of creating a cron job that the sidecar rejects, when the credentials cannot be decoded.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationBasicAuthFailsOnInvalidConfig() {

	// basicAuth without a username and password is rejected when the config is decoded
	function := suite.newFunctionWithHTTPAndCronTriggers("cron-basic-invalid", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
	})
	suite.setKubeCronTriggerModeWithFunctionAuth()

	_, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().Error(err)
	suite.Require().Contains(errors.GetErrorStackString(err, -1),
		"Failed to decode basicAuth config for cron pod enrichment")
}

// TestCronTriggerWithFunctionAuthenticationBasicAuthFailsOnMissingSecret verifies that basicAuth mode fails the
// reconcile when the password is scrubbed but the function's Secret holding it cannot be found.
func (suite *lazyTestSuite) TestCronTriggerWithFunctionAuthenticationBasicAuthFailsOnMissingSecret() {
	const passwordRef = functionconfig.ReferencePrefix + "/spec/triggers/http/attributes/authentication/basicauth/password"

	function := suite.newFunctionWithHTTPAndCronTriggers("cron-basic-no-secret", map[string]interface{}{
		auth.AttributeAuthenticationMode: string(auth.AuthenticationModeBasicAuth),
		"authentication": map[string]interface{}{
			"basicAuth": map[string]interface{}{"username": "ref-user", "password": passwordRef},
		},
	})
	suite.setKubeCronTriggerModeWithFunctionAuth()

	_, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().Error(err)
	suite.Require().Contains(errors.GetErrorStackString(err, -1),
		"Failed to get function secret name for cron basicAuth enrichment")
}

// newFunctionWithHTTPAndCronTriggers returns a project function with an HTTP trigger of the given attributes
// and a cron trigger whose service account is "nuclio".
func (suite *lazyTestSuite) newFunctionWithHTTPAndCronTriggers(functionName string,
	httpTriggerAttributes map[string]interface{}) *nuclioio.NuclioFunction {

	function := suite.getFunctionInstanceWithDefaultProbes(functionName)
	function.Namespace = "default"
	if function.Labels == nil {
		function.Labels = map[string]string{}
	}
	function.Labels[common.NuclioResourceLabelKeyProjectName] = "test-project"
	function.Spec.Triggers = map[string]functionconfig.Trigger{
		"http": {Kind: "http", Attributes: httpTriggerAttributes},
		"cron": {Kind: "cron", Attributes: map[string]interface{}{
			"schedule":       "*/1 * * * *",
			"serviceAccount": "nuclio",
		}},
	}
	return function
}

// createFunctionCronJob reconciles the function with function-level authentication enabled
// and returns its single CronJob.
func (suite *lazyTestSuite) createFunctionCronJob(function *nuclioio.NuclioFunction) *batchv1.CronJob {
	suite.setKubeCronTriggerModeWithFunctionAuth()

	resources, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().NoError(err)

	cronJobs, err := resources.CronJobs()
	suite.Require().NoError(err)
	suite.Require().Len(cronJobs, 1)

	return cronJobs[0]
}

// setKubeCronTriggerModeWithFunctionAuth swaps the platform config to kube cron mode with
// function-level authentication enabled — the prerequisite for cron credential injection.
func (suite *lazyTestSuite) setKubeCronTriggerModeWithFunctionAuth() {
	platformConfiguration, err := platformconfig.NewPlatformConfig("")
	suite.Require().NoError(err)
	platformConfiguration.CronTriggerCreationMode = platformconfig.KubeCronTriggerCreationMode
	platformConfiguration.Authentication = &platformconfig.Authentication{
		FunctionAuthenticationEnabled: true,
	}
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: platformConfiguration,
	})
}

// setKubeCronTriggerMode swaps the suite's platform configuration to one that creates
// cron triggers as k8s CronJobs (the path the security fix lives in).
func (suite *lazyTestSuite) setKubeCronTriggerMode() {
	platformConfiguration, err := platformconfig.NewPlatformConfig("")
	suite.Require().NoError(err)
	platformConfiguration.CronTriggerCreationMode = platformconfig.KubeCronTriggerCreationMode
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: platformConfiguration,
	})
}

// deployFunctionWithCronTrigger creates a NuclioFunction with a single cron trigger,
// runs the reconciliation path, and returns the resulting k8s CronJob.
func (suite *lazyTestSuite) deployFunctionWithCronTrigger(
	functionName string,
	triggerAttributes map[string]interface{}) *batchv1.CronJob {

	functionInstance := suite.getFunctionInstanceWithDefaultProbes(functionName)

	functionInstance.Spec.Triggers = map[string]functionconfig.Trigger{
		"cron-trigger": {
			Kind:       "cron",
			Name:       "cron-trigger",
			Attributes: triggerAttributes,
		},
	}

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)

	cronJobs, err := resources.CronJobs()
	suite.Require().NoError(err)
	suite.Require().Len(cronJobs, 1,
		"expected exactly one CronJob from a single cron trigger")

	return cronJobs[0]
}

// collectHeaderArgs returns the values of all `--header <K: V>` pairs in args whose
// key starts with the given prefix, in encounter order.
func (suite *lazyTestSuite) collectHeaderArgs(args []string, keyPrefix string) []string {
	var headerValues []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] != "--header" {
			continue
		}
		if strings.HasPrefix(args[i+1], keyPrefix) {
			headerValues = append(headerValues, args[i+1])
		}
	}
	return headerValues
}

func (suite *lazyTestSuite) generateFunctionWithIngress(functionName, host string, annotations map[string]string) nuclioio.NuclioFunction {
	one := 1
	if host == "" {
		host = "something.com"
	}
	defaultHTTPTrigger := functionconfig.GetDefaultHTTPTrigger()
	defaultHTTPTrigger.Attributes = map[string]interface{}{
		"ingresses": map[string]interface{}{
			"0": map[string]interface{}{
				"host":  host,
				"paths": []string{"/"},
			},
		},
	}
	if annotations != nil {
		defaultHTTPTrigger.Annotations = annotations
	}

	function := nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{
			Name: functionName,
		},
		Spec: functionconfig.Spec{
			Replicas: &one,
			Triggers: map[string]functionconfig.Trigger{
				defaultHTTPTrigger.Name: defaultHTTPTrigger,
			},
		},
	}
	return function
}

func (suite *lazyTestSuite) getIngressRuleByHost(rules []networkingv1.IngressRule, host string) *networkingv1.IngressRule {
	for _, rule := range rules {
		if rule.Host == host {
			return &rule
		}
	}

	suite.Failf("Could not find host in rules: %s", host)
	return nil
}

func (suite *lazyTestSuite) getFunctionInstanceWithDefaultProbes(funcName string) *nuclioio.NuclioFunction {
	functionInstance := &nuclioio.NuclioFunction{}
	functionInstance.Name = funcName
	functionInstance.Spec.LivenessProbe = platformconfig.DefaultLivenessProbeConfiguration
	functionInstance.Spec.ReadinessProbe = platformconfig.DefaultReadinessProbeConfiguration

	return functionInstance
}

// TestAugmentedConfigMergesFunctionEnvironment verifies that a function augmented config injects its
// environment into the deployed function without dropping the environment the user supplied
func (suite *lazyTestSuite) TestAugmentedConfigMergesFunctionEnvironment() {
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: &platformconfig.Config{
			FunctionAugmentedConfigs: []platformconfig.LabelSelectorAndConfig{
				{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "hi",
						},
					},
					FunctionConfig: functionconfig.Config{
						Spec: functionconfig.Spec{
							Env: []v1.EnvVar{
								{Name: "INJECTED_FROM_AUGMENTED_CONFIG", Value: "true"},

								// overrides a user supplied variable of the same name
								{Name: "SHARED_VAR", Value: "augmented-value"},
							},
							EnvFrom: []v1.EnvFromSource{
								{
									SecretRef: &v1.SecretEnvSource{
										LocalObjectReference: v1.LocalObjectReference{Name: "augmented-secret"},
									},
								},
							},
						},
					},
				},
			},
		},
	})

	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-env-test")
	functionInstance.Labels = map[string]string{

		// matches the augmented config label selector
		"app": "hi",
	}
	functionInstance.Spec.Env = []v1.EnvVar{
		{Name: "USER_CUSTOM_VAR", Value: "should-survive"},
		{Name: "SHARED_VAR", Value: "original-value"},
		{
			Name: "USER_VAR_FROM_SECRET",
			ValueFrom: &v1.EnvVarSource{
				SecretKeyRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: "user-secret"},
					Key:                  "user-key",
				},
			},
		},
	}
	functionInstance.Spec.EnvFrom = []v1.EnvFromSource{
		{
			ConfigMapRef: &v1.ConfigMapEnvSource{
				LocalObjectReference: v1.LocalObjectReference{Name: "user-configmap"},
			},
		},
	}

	// keep the user supplied environment aside, to later verify the function instance itself wasn't augmented
	userEnv := append([]v1.EnvVar(nil), functionInstance.Spec.Env...)
	userEnvFrom := append([]v1.EnvFromSource(nil), functionInstance.Spec.EnvFrom...)

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	suite.Require().NotNil(resources)

	deployment, err := resources.Deployment()
	suite.Require().NoError(err)
	container := deployment.Spec.Template.Spec.Containers[0]

	// user supplied environment variables must not be clobbered by the augmented config
	suite.Require().Equal("should-survive", suite.getEnvVarByName(container.Env, "USER_CUSTOM_VAR").Value)

	// environment variables from the augmented config must be injected
	suite.Require().Equal("true", suite.getEnvVarByName(container.Env, "INJECTED_FROM_AUGMENTED_CONFIG").Value)

	// on a name collision, the augmented config wins
	suite.Require().Equal("augmented-value", suite.getEnvVarByName(container.Env, "SHARED_VAR").Value)

	// a user supplied variable holding a reference keeps it, rather than being flattened to an empty value
	suite.Require().Equal(userEnv[2].ValueFrom, suite.getEnvVarByName(container.Env, "USER_VAR_FROM_SECRET").ValueFrom)

	// envFrom sources of both the user and the augmented config are kept
	suite.Require().Equal([]v1.EnvFromSource{
		{
			SecretRef: &v1.SecretEnvSource{
				LocalObjectReference: v1.LocalObjectReference{Name: "augmented-secret"},
			},
		},
		userEnvFrom[0],
	}, container.EnvFrom)

	// the merged environment keeps the user supplied order, with the augmented-only variables appended
	suite.Require().Equal([]string{
		"USER_CUSTOM_VAR",
		"SHARED_VAR",
		"USER_VAR_FROM_SECRET",
		"INJECTED_FROM_AUGMENTED_CONFIG",
	}, suite.getEnvVarNames(container.Env)[:4])

	// the augmented config is a deploy time overlay - the function instance the caller passed, which the
	// function operator persists back to the function CRD, must be left as the user wrote it
	suite.Require().Equal(userEnv, functionInstance.Spec.Env)
	suite.Require().Equal(userEnvFrom, functionInstance.Spec.EnvFrom)

	// reconciling again must yield the very same environment, in the same order, so that the deployment
	// isn't rolled out on every reconciliation
	secondResources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	secondDeployment, err := secondResources.Deployment()
	suite.Require().NoError(err)
	suite.Require().Equal(container.Env, secondDeployment.Spec.Template.Spec.Containers[0].Env)
	suite.Require().Equal(container.EnvFrom, secondDeployment.Spec.Template.Spec.Containers[0].EnvFrom)
}

func (suite *lazyTestSuite) getEnvVarByName(env []v1.EnvVar, name string) v1.EnvVar {
	for _, envVar := range env {
		if envVar.Name == name {
			return envVar
		}
	}

	suite.Failf("Could not find env var in container environment", "name: %s", name)
	return v1.EnvVar{}
}

func (suite *lazyTestSuite) getEnvVarNames(env []v1.EnvVar) []string {
	var names []string
	for _, envVar := range env {
		names = append(names, envVar.Name)
	}

	return names
}

func (suite *lazyTestSuite) TestResolveReadinessVerifierMaxWaitMs() {
	for _, testCase := range []struct {
		name              string
		state             functionconfig.FunctionState
		expectedMaxWaitMs int
	}{
		{name: "scaling from zero polls fast", state: functionconfig.FunctionStateWaitingForScaleResourcesFromZero, expectedMaxWaitMs: 250},
		{name: "deploy keeps default backoff", state: functionconfig.FunctionStateWaitingForResourceConfiguration, expectedMaxWaitMs: 2000},
		{name: "scaling to zero keeps default backoff", state: functionconfig.FunctionStateWaitingForScaleResourcesToZero, expectedMaxWaitMs: 2000},
	} {
		suite.Run(testCase.name, func() {
			function := &nuclioio.NuclioFunction{Status: functionconfig.Status{State: testCase.state}}
			suite.Require().Equal(testCase.expectedMaxWaitMs, resolveReadinessVerifierMaxWaitMs(function))
		})
	}
}

// TestDefaultFunctionPodLabelsOnCreate verifies the platform default pod labels reach the deployment's pod template
// only - the immutable selector and every other function resource must not carry them
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsOnCreate() {
	suite.setDefaultFunctionPodLabels(map[string]string{
		"azure.workload.identity/use": "true",
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")

	resources := suite.createOrUpdateFunctionResources(function)

	deployment, err := resources.Deployment()
	suite.Require().NoError(err)
	templateLabels := deployment.Spec.Template.Labels
	suite.Require().Equal("true", templateLabels["azure.workload.identity/use"])
	suite.Require().Equal("func-name", templateLabels[common.NuclioResourceLabelKeyFunctionName])
	suite.Require().Equal("function", templateLabels[common.NuclioLabelKeyClass])
	suite.Require().True(labels.SelectorFromSet(deployment.Spec.Selector.MatchLabels).Matches(labels.Set(templateLabels)),
		"the pod template must keep matching the deployment selector")

	suite.Require().NotContains(deployment.Spec.Selector.MatchLabels, "azure.workload.identity/use")
	suite.Require().NotContains(deployment.Labels, "azure.workload.identity/use")
	suite.Require().Equal("azure.workload.identity/use",
		deployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels])

	service, err := resources.Service()
	suite.Require().NoError(err)
	suite.Require().NotContains(service.Labels, "azure.workload.identity/use")
	suite.Require().NotContains(service.Spec.Selector, "azure.workload.identity/use")

	configMap, err := resources.ConfigMap()
	suite.Require().NoError(err)
	suite.Require().NotContains(configMap.Labels, "azure.workload.identity/use")
}

// TestDefaultFunctionPodLabelsFunctionLabelTakesPrecedence verifies a function label wins over a default of the same key
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsFunctionLabelTakesPrecedence() {
	suite.setDefaultFunctionPodLabels(map[string]string{
		"team": "platform",
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	function.Labels = map[string]string{
		"team": "data",
	}

	deployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("data", deployment.Spec.Template.Labels["team"])
	suite.Require().Equal("data", deployment.Spec.Selector.MatchLabels["team"])
}

// TestDefaultFunctionPodLabelsEmpty verifies that without defaults the pod template labels are the function labels
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsEmpty() {
	for _, testCase := range []struct {
		name      string
		podLabels map[string]string
	}{
		{name: "nil"},
		{name: "empty map", podLabels: map[string]string{}},
	} {
		suite.Run(testCase.name, func() {
			suite.setDefaultFunctionPodLabels(testCase.podLabels)
			function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-" + strings.ReplaceAll(testCase.name, " ", "-"))
			function.Labels = map[string]string{
				"team": "data",
			}

			deployment := suite.createOrUpdateFunctionDeployment(function)
			suite.Require().Equal(deployment.Spec.Selector.MatchLabels, deployment.Spec.Template.Labels)

			// the deployment object additionally carries the component label, which never reaches the pod template
			suite.Require().Equal(map[string]string(labels.Merge(deployment.Spec.Template.Labels, labels.Set{
				common.KubernetesLabelKeyComponent: common.NuclioLabelValueFunctionComponent,
			})), deployment.Labels)
		})
	}
}

// TestDefaultFunctionPodLabelsAddedOnUpdate verifies a default added after the function was created reaches its pod
// template on the next reconciliation, while the immutable selector is left untouched
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsAddedOnUpdate() {
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")

	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().NotContains(createdDeployment.Spec.Template.Labels, "azure.workload.identity/use")

	suite.setDefaultFunctionPodLabels(map[string]string{
		"azure.workload.identity/use": "true",
	})

	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("true", updatedDeployment.Spec.Template.Labels["azure.workload.identity/use"])
	suite.Require().Equal(createdDeployment.Spec.Selector, updatedDeployment.Spec.Selector)
	suite.Require().Equal(createdDeployment.Labels, updatedDeployment.Labels)
}

// TestDefaultFunctionPodLabelsChangedOrRemovedOnUpdate verifies that changing or removing a default changes or removes
// the label on an existing function pod template, while labels that didn't come from the defaults are kept
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsChangedOrRemovedOnUpdate() {
	suite.setDefaultFunctionPodLabels(map[string]string{
		"a": "1",
		"b": "2",
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("a,b", createdDeployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels])

	suite.setDefaultFunctionPodLabels(map[string]string{
		"a": "changed",
	})
	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("changed", updatedDeployment.Spec.Template.Labels["a"])
	suite.Require().NotContains(updatedDeployment.Spec.Template.Labels, "b")
	suite.Require().Equal("a", updatedDeployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels])

	suite.setDefaultFunctionPodLabels(nil)
	updatedDeployment = suite.createOrUpdateFunctionDeployment(function)
	suite.Require().NotContains(updatedDeployment.Spec.Template.Labels, "a")
	suite.Require().NotContains(updatedDeployment.Annotations, common.NuclioAnnotationKeyDefaultFunctionPodLabels)
	suite.Require().Equal(createdDeployment.Spec.Selector.MatchLabels, updatedDeployment.Spec.Template.Labels)
}

// TestDefaultFunctionPodLabelsSelectorLabelsKeptOnUpdate verifies a recorded default label the deployment selector has
// is never removed, so the pod template keeps matching the immutable selector
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsSelectorLabelsKeptOnUpdate() {
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	createdDeployment := suite.createOrUpdateFunctionDeployment(function)

	createdDeployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels] =
		common.NuclioResourceLabelKeyFunctionName
	_, err := suite.kubeClientSet.AppsV1().Deployments(function.Namespace).Update(suite.ctx,
		createdDeployment,
		metav1.UpdateOptions{})
	suite.Require().NoError(err)

	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("func-name", updatedDeployment.Spec.Template.Labels[common.NuclioResourceLabelKeyFunctionName])
	suite.Require().True(labels.SelectorFromSet(updatedDeployment.Spec.Selector.MatchLabels).
		Matches(labels.Set(updatedDeployment.Spec.Template.Labels)),
		"the pod template must keep matching the deployment selector")
}

// TestDefaultFunctionPodLabelsFunctionLabelAddedLater verifies a label the function sets after a default of the same
// key was applied takes the key over from the defaults
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsFunctionLabelAddedLater() {
	suite.setDefaultFunctionPodLabels(map[string]string{
		"team": "platform",
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("platform", createdDeployment.Spec.Template.Labels["team"])

	function.Labels = map[string]string{
		"team": "data",
	}
	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().NotEqual("platform", updatedDeployment.Spec.Template.Labels["team"])
	suite.Require().NotContains(updatedDeployment.Annotations, common.NuclioAnnotationKeyDefaultFunctionPodLabels)
}

// TestDefaultFunctionPodLabelsNoChanges verifies reconciling a function with defaults repeatedly yields the same
// deployment, so it doesn't roll the function pods
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsNoChanges() {
	suite.setDefaultFunctionPodLabels(map[string]string{
		"azure.workload.identity/use": "true",
		"team":                        "platform",
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	function.Labels = map[string]string{
		"team": "data",
	}

	// fixed replicas, so the deployment replicas aren't resolved from the current deployment status on update
	one := 1
	function.Spec.Replicas = &one

	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	for i := 0; i < 10; i++ {
		updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
		suite.Require().Empty(cmp.Diff(createdDeployment, updatedDeployment))
	}
}

// TestDefaultFunctionPodLabelsWithAugmentedConfig verifies the defaults are added after a matching function augmented
// config enriches the deployment: labels the augmented config adds to the selector are on the pod template too, the
// augmented pod template labels win over the defaults, and the defaults never reach the selector
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsWithAugmentedConfig() {
	platformConfiguration, err := platformconfig.NewPlatformConfig("")
	suite.Require().NoError(err)
	platformConfiguration.Kube.DefaultFunctionPodLabels = map[string]string{
		"default-label": "true",
		"x":             "platform",
	}
	platformConfiguration.FunctionAugmentedConfigs = []platformconfig.LabelSelectorAndConfig{
		{
			LabelSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					common.NuclioLabelKeyClass: "function",
				},
			},
			Kubernetes: platformconfig.Kubernetes{
				Deployment: &appsv1.Deployment{
					Spec: appsv1.DeploymentSpec{
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"augmented-selector": "true",
							},
						},
						Template: v1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"augmented-template": "true",
									"x":                  "augmented",
								},
							},
						},
					},
				},
			},
		},
	}
	suite.client.SetPlatformConfigurationProvider(&mockedPlatformConfigurationProvider{
		platformConfiguration: platformConfiguration,
	})
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")

	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)

	for _, deployment := range []*appsv1.Deployment{createdDeployment, updatedDeployment} {
		selectorLabels := deployment.Spec.Selector.MatchLabels
		templateLabels := deployment.Spec.Template.Labels

		suite.Require().Equal("true", selectorLabels["augmented-selector"])
		suite.Require().True(labels.SelectorFromSet(selectorLabels).Matches(labels.Set(templateLabels)),
			"the pod template must keep matching the deployment selector")
		suite.Require().Equal("true", templateLabels["augmented-template"])
		suite.Require().Equal("augmented", templateLabels["x"])
		suite.Require().Equal("true", templateLabels["default-label"])
		suite.Require().NotContains(selectorLabels, "default-label")
	}
	suite.Require().Equal(createdDeployment.Spec.Selector, updatedDeployment.Spec.Selector)
}

// TestDefaultFunctionPodLabelsWithAugmentedConfigOnUpdate verifies the augmented pod template labels win over the
// defaults on update as on create, when both are configured after the function was created
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsWithAugmentedConfigOnUpdate() {
	function := suite.getFunctionInstanceWithDefaultPodLabelsTest("func-name")
	createdDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().NotContains(createdDeployment.Spec.Template.Labels, "x")

	platformConfiguration := suite.client.platformConfigurationProvider.GetPlatformConfiguration()
	platformConfiguration.Kube.DefaultFunctionPodLabels = map[string]string{
		"default-label": "true",
		"x":             "platform",
	}
	platformConfiguration.FunctionAugmentedConfigs = []platformconfig.LabelSelectorAndConfig{
		{
			LabelSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					common.NuclioLabelKeyClass: "function",
				},
			},
			Kubernetes: platformconfig.Kubernetes{
				Deployment: &appsv1.Deployment{
					Spec: appsv1.DeploymentSpec{
						Template: v1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"x": "augmented",
								},
							},
						},
					},
				},
			},
		},
	}
	defer func() {
		platformConfiguration.Kube.DefaultFunctionPodLabels = nil
		platformConfiguration.FunctionAugmentedConfigs = nil
	}()

	updatedDeployment := suite.createOrUpdateFunctionDeployment(function)
	suite.Require().Equal("augmented", updatedDeployment.Spec.Template.Labels["x"])
	suite.Require().Equal("true", updatedDeployment.Spec.Template.Labels["default-label"])
	suite.Require().Equal("default-label",
		updatedDeployment.Annotations[common.NuclioAnnotationKeyDefaultFunctionPodLabels])
}

// TestDefaultFunctionPodLabelsNotOnCronTriggerCronJob verifies the cron trigger CronJob pods don't get the defaults,
// while the function pods do
func (suite *lazyTestSuite) TestDefaultFunctionPodLabelsNotOnCronTriggerCronJob() {
	suite.setKubeCronTriggerMode()
	suite.setDefaultFunctionPodLabels(map[string]string{
		"azure.workload.identity/use": "true",
	})

	cronJob := suite.deployFunctionWithCronTrigger("test-func", map[string]interface{}{
		"schedule": "*/1 * * * *",
	})
	suite.Require().NotContains(cronJob.Labels, "azure.workload.identity/use")
	suite.Require().NotContains(cronJob.Spec.JobTemplate.Labels, "azure.workload.identity/use")
	suite.Require().NotContains(cronJob.Spec.JobTemplate.Spec.Template.Labels, "azure.workload.identity/use")

	deployments, err := suite.kubeClientSet.AppsV1().Deployments("").List(suite.ctx, metav1.ListOptions{})
	suite.Require().NoError(err)
	suite.Require().Len(deployments.Items, 1)
	suite.Require().Equal("true", deployments.Items[0].Spec.Template.Labels["azure.workload.identity/use"])
}

func (suite *lazyTestSuite) setDefaultFunctionPodLabels(podLabels map[string]string) {
	suite.client.platformConfigurationProvider.GetPlatformConfiguration().Kube.DefaultFunctionPodLabels = podLabels
}

func (suite *lazyTestSuite) getFunctionInstanceWithDefaultPodLabelsTest(functionName string) *nuclioio.NuclioFunction {
	function := suite.getFunctionInstanceWithDefaultProbes(functionName)
	function.Namespace = "test-namespace"
	return function
}

func (suite *lazyTestSuite) createOrUpdateFunctionResources(function *nuclioio.NuclioFunction) Resources {
	resources, err := suite.client.CreateOrUpdate(suite.ctx, function)
	suite.Require().NoError(err)
	return resources
}

func (suite *lazyTestSuite) createOrUpdateFunctionDeployment(function *nuclioio.NuclioFunction) *appsv1.Deployment {
	deployment, err := suite.createOrUpdateFunctionResources(function).Deployment()
	suite.Require().NoError(err)
	return deployment
}

func (suite *lazyTestSuite) TestDeploymentComponentLabel() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")
	functionInstance.Labels = map[string]string{
		common.KubernetesLabelKeyComponent: "user-component",
	}

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)
	service, err := resources.Service()
	suite.Require().NoError(err)

	// the Deployment object carries the component label, overriding the user value
	suite.Require().Equal(common.NuclioLabelValueFunctionComponent,
		deployment.Labels[common.KubernetesLabelKeyComponent])

	// selectors and pod labels keep the function labels as they were
	suite.Require().Equal("user-component",
		deployment.Spec.Selector.MatchLabels[common.KubernetesLabelKeyComponent])
	suite.Require().Equal("user-component",
		deployment.Spec.Template.Labels[common.KubernetesLabelKeyComponent])
	suite.Require().Equal("user-component",
		service.Spec.Selector[common.KubernetesLabelKeyComponent])
}

func (suite *lazyTestSuite) TestDeploymentComponentLabelOnUpdate() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")

	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	deployment, err := resources.Deployment()
	suite.Require().NoError(err)

	// simulate a Deployment created before the component label existed
	delete(deployment.Labels, common.KubernetesLabelKeyComponent)
	_, err = suite.kubeClientSet.AppsV1().
		Deployments(deployment.Namespace).
		Update(suite.ctx, deployment, metav1.UpdateOptions{})
	suite.Require().NoError(err)
	selectorBeforeUpdate := deployment.Spec.Selector.DeepCopy()

	resources, err = suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	updatedDeployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Equal(common.NuclioLabelValueFunctionComponent,
		updatedDeployment.Labels[common.KubernetesLabelKeyComponent])
	suite.Require().Equal(selectorBeforeUpdate, updatedDeployment.Spec.Selector)
	suite.Require().NotContains(updatedDeployment.Spec.Template.Labels, common.KubernetesLabelKeyComponent)
}

func (suite *lazyTestSuite) TestDeploymentReadinessTimeoutAnnotation() {
	for _, testCase := range []struct {
		name                    string
		readinessTimeoutSeconds int
		functionAnnotations     map[string]string
		expectedValue           string
	}{
		{
			name:                    "function-timeout",
			readinessTimeoutSeconds: 500,
			expectedValue:           "500",
		},
		{
			name:          "platform-default",
			expectedValue: strconv.Itoa(platformconfig.DefaultFunctionReadinessTimeoutSeconds),
		},
		{
			name:                    "user-annotation-overridden",
			readinessTimeoutSeconds: 500,
			functionAnnotations: map[string]string{
				common.NuclioAnnotationKeyReadinessTimeoutSeconds: "1",
			},
			expectedValue: "500",
		},
	} {
		suite.Run(testCase.name, func() {
			functionInstance := suite.getFunctionInstanceWithDefaultProbes(testCase.name)
			functionInstance.Spec.ReadinessTimeoutSeconds = testCase.readinessTimeoutSeconds
			functionInstance.Annotations = testCase.functionAnnotations

			resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
			suite.Require().NoError(err)
			deployment, err := resources.Deployment()
			suite.Require().NoError(err)

			suite.Require().Equal(testCase.expectedValue,
				deployment.Annotations[common.NuclioAnnotationKeyReadinessTimeoutSeconds])

			// function annotations are also copied to the pod template, so only check it when there are none
			if testCase.functionAnnotations == nil {
				suite.Require().NotContains(deployment.Spec.Template.Annotations,
					common.NuclioAnnotationKeyReadinessTimeoutSeconds)
			}
		})
	}
}

func (suite *lazyTestSuite) TestDeploymentReadinessTimeoutAnnotationOnUpdate() {
	functionInstance := suite.getFunctionInstanceWithDefaultProbes("func-name")

	_, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)

	functionInstance.Spec.ReadinessTimeoutSeconds = 500
	resources, err := suite.client.CreateOrUpdate(suite.ctx, functionInstance)
	suite.Require().NoError(err)
	updatedDeployment, err := resources.Deployment()
	suite.Require().NoError(err)

	suite.Require().Equal("500", updatedDeployment.Annotations[common.NuclioAnnotationKeyReadinessTimeoutSeconds])
}

func (suite *lazyTestSuite) TestWaitFunctionDeploymentReadinessRollout() {
	one := int32(1)
	zero := int32(0)

	for _, testCase := range []struct {
		name          string
		generation    int64
		replicas      *int32
		status        appsv1.DeploymentStatus
		expectedReady bool
	}{
		{
			name:       "oldPodKeepsDeploymentAvailableWhileNewPodStarts",
			generation: 2,
			replicas:   &one,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 2,
				Replicas:           2,
				UpdatedReplicas:    1,
				AvailableReplicas:  1,
			},
		},
		{
			name:       "oldPodStillRunningAfterNewPodIsAvailable",
			generation: 2,
			replicas:   &one,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 2,
				Replicas:           2,
				UpdatedReplicas:    1,
				AvailableReplicas:  2,
			},
		},
		{
			name:       "generationNotObservedYet",
			generation: 2,
			replicas:   &one,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				Replicas:           1,
				UpdatedReplicas:    1,
				AvailableReplicas:  1,
			},
		},
		{
			name:       "rolloutComplete",
			generation: 2,
			replicas:   &one,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 2,
				Replicas:           1,
				UpdatedReplicas:    1,
				AvailableReplicas:  1,
			},
			expectedReady: true,
		},
		{
			name:       "replicasUnsetDefaultsToOne",
			generation: 1,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				Replicas:           1,
				UpdatedReplicas:    1,
				AvailableReplicas:  1,
			},
			expectedReady: true,
		},
		{
			name:       "scaledToZero",
			generation: 3,
			replicas:   &zero,
			status: appsv1.DeploymentStatus{
				ObservedGeneration: 3,
			},
			expectedReady: true,
		},
	} {
		suite.Run(testCase.name, func() {
			functionInstance := &nuclioio.NuclioFunction{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rollout-function",
					Namespace: "test-namespace",
				},
			}

			testCase.status.Conditions = []appsv1.DeploymentCondition{
				{
					Type:   appsv1.DeploymentAvailable,
					Status: v1.ConditionTrue,
					Reason: "MinimumReplicasAvailable",
				},
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:       platformkube.DeploymentNameFromFunctionName(functionInstance.Name),
					Namespace:  functionInstance.Namespace,
					Generation: testCase.generation,
				},
				Spec:   appsv1.DeploymentSpec{Replicas: testCase.replicas},
				Status: testCase.status,
			}
			_, err := suite.kubeClientSet.AppsV1().
				Deployments(functionInstance.Namespace).
				Create(suite.ctx, deployment, metav1.CreateOptions{})
			suite.Require().NoError(err)
			defer func() {
				err := suite.kubeClientSet.AppsV1().
					Deployments(functionInstance.Namespace).
					Delete(suite.ctx, deployment.Name, metav1.DeleteOptions{})
				suite.Require().NoError(err)
			}()

			state, err := suite.client.waitFunctionDeploymentReadiness(suite.ctx, functionInstance, time.Now())
			if testCase.expectedReady {
				suite.Require().NoError(err)
				suite.Require().Equal(functionconfig.FunctionStateReady, state)
			} else {
				suite.Require().Error(err)
				suite.Require().Empty(state)
			}
		})
	}
}

func TestLazyTestSuite(t *testing.T) {
	suite.Run(t, new(lazyTestSuite))
}
