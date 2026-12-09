//go:build test_unit

/*
Copyright 2026 The Nuclio Authors.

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
	"testing"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	mockplatform "github.com/nuclio/nuclio/pkg/platform/mock"
	"github.com/nuclio/nuclio/pkg/platformconfig"

	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DeployerTestSuite struct {
	suite.Suite
	deployer *Deployer
}

func (suite *DeployerTestSuite) SetupSuite() {
	suite.deployer = suite.newDeployer(false)
}

// TestPopulateFunctionKeepsStoredLabelsOnUpdate pins the behavior the migration label relies on: an update
// keeps the stored labels, so internal bookkeeping is never erased by a client request. Annotations are
// deliberately replaced.
func (suite *DeployerTestSuite) TestPopulateFunctionKeepsStoredLabelsOnUpdate() {
	for _, testCase := range []struct {
		name            string
		functionExisted bool
		expectedLabels  map[string]string
	}{
		{
			name:            "an update keeps the stored labels",
			functionExisted: true,
			expectedLabels: map[string]string{
				common.NuclioLabelKeyMigrationFunctionAuth: common.NuclioLabelValueMigrationApplied,
			},
		},
		{
			name:            "a create takes the request's labels",
			functionExisted: false,
			expectedLabels:  map[string]string{"user-label": "value"},
		},
	} {
		suite.Run(testCase.name, func() {
			functionInstance := &nuclioio.NuclioFunction{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						common.NuclioLabelKeyMigrationFunctionAuth: common.NuclioLabelValueMigrationApplied,
					},
				},
			}

			functionConfig := &functionconfig.Config{
				Meta: functionconfig.Meta{
					Name:      "func",
					Namespace: "namespace",

					// as a real client sends it: user labels only, no internal migration label
					Labels: map[string]string{"user-label": "value"},
				},
			}

			err := suite.deployer.populateFunction(functionConfig,
				&functionconfig.Status{State: functionconfig.FunctionStateWaitingForResourceConfiguration},
				functionInstance,
				testCase.functionExisted)
			suite.Require().NoError(err)
			suite.Require().Equal(testCase.expectedLabels, functionInstance.Labels)
		})
	}
}

// TestPopulateFunctionTrustedIssuerLabel verifies that the trusted issuer label follows the function's authentication
// mode on create and update, while the other stored labels are kept.
func (suite *DeployerTestSuite) TestPopulateFunctionTrustedIssuerLabel() {
	const issuerName = "bank-customers"

	for _, testCase := range []struct {
		name                          string
		functionAuthenticationEnabled bool
		authenticationMode            auth.AuthenticationMode
		functionExisted               bool
		storedLabels                  map[string]string
		expectedLabels                map[string]string
	}{
		{
			name:                          "update external mode adds label",
			functionAuthenticationEnabled: true,
			authenticationMode:            auth.AuthenticationModeExternal,
			functionExisted:               true,
			storedLabels:                  map[string]string{"stored-label": "value"},
			expectedLabels:                map[string]string{"stored-label": "value", common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
		},
		{
			name:                          "update external mode replaces label",
			functionAuthenticationEnabled: true,
			authenticationMode:            auth.AuthenticationModeExternal,
			functionExisted:               true,
			storedLabels:                  map[string]string{common.NuclioResourceLabelKeyTrustedIssuer: "old-issuer"},
			expectedLabels:                map[string]string{common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
		},
		{
			name:                          "update other mode removes label",
			functionAuthenticationEnabled: true,
			authenticationMode:            auth.AuthenticationModeAPI,
			functionExisted:               true,
			storedLabels:                  map[string]string{"stored-label": "value", common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
			expectedLabels:                map[string]string{"stored-label": "value"},
		},
		{
			name:                          "update with no stored labels",
			functionAuthenticationEnabled: true,
			authenticationMode:            auth.AuthenticationModeExternal,
			functionExisted:               true,
			expectedLabels:                map[string]string{common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
		},
		{
			name:                          "create external mode adds label",
			functionAuthenticationEnabled: true,
			authenticationMode:            auth.AuthenticationModeExternal,
			expectedLabels:                map[string]string{"user-label": "value", common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
		},
		{
			name:               "feature disabled adds no label",
			authenticationMode: auth.AuthenticationModeExternal,
			functionExisted:    true,
			storedLabels:       map[string]string{common.NuclioResourceLabelKeyTrustedIssuer: issuerName},
			expectedLabels:     map[string]string{},
		},
	} {
		suite.Run(testCase.name, func() {
			deployer := suite.newDeployer(testCase.functionAuthenticationEnabled)

			functionInstance := &nuclioio.NuclioFunction{ObjectMeta: metav1.ObjectMeta{Labels: testCase.storedLabels}}
			functionConfig := suite.getTestFunctionConfig(testCase.authenticationMode, issuerName)
			err := deployer.populateFunction(functionConfig,
				&functionconfig.Status{State: functionconfig.FunctionStateWaitingForResourceConfiguration},
				functionInstance,
				testCase.functionExisted)
			suite.Require().NoError(err)
			suite.Require().Equal(testCase.expectedLabels, functionInstance.Labels)
		})
	}
}

// --- test helpers ---

func (suite *DeployerTestSuite) newDeployer(functionAuthenticationEnabled bool) *Deployer {
	platformMock := &mockplatform.Platform{}
	platformMock.On("GetConfig").Return(&platformconfig.Config{
		Authentication: &platformconfig.Authentication{
			FunctionAuthenticationEnabled: functionAuthenticationEnabled,
			DefaultMode:                   auth.AuthenticationModeNone,
		},
	})
	return &Deployer{platform: platformMock}
}

func (suite *DeployerTestSuite) getTestFunctionConfig(authMode auth.AuthenticationMode, issuerName string) *functionconfig.Config {
	testConfig := &functionconfig.Config{
		Meta: functionconfig.Meta{
			Name:      "func",
			Namespace: "namespace",
			Labels:    map[string]string{"user-label": "value"},
		},
		Spec: functionconfig.Spec{
			Triggers: map[string]functionconfig.Trigger{
				"http": {
					Kind: "http",
					Attributes: map[string]interface{}{
						auth.AttributeAuthenticationMode: string(authMode),
					},
				},
			},
		},
	}

	if authMode == auth.AuthenticationModeExternal {
		testConfig.Spec.Triggers["http"].Attributes[auth.AttributeAuthentication] = map[string]interface{}{
			auth.AttributeExternal: map[string]interface{}{auth.AttributeIssuer: issuerName},
		}
	}

	return testConfig
}

func TestDeployerTestSuite(t *testing.T) {
	suite.Run(t, new(DeployerTestSuite))
}
