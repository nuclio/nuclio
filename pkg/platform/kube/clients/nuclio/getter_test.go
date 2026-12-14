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
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/platform"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	nuclioiofake "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned/fake"

	"github.com/nuclio/logger"
	"github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type GetterTestSuite struct {
	suite.Suite
	logger logger.Logger
}

func (suite *GetterTestSuite) SetupSuite() {
	var err error
	suite.logger, err = nucliozap.NewNuclioZapTest("test")
	suite.Require().NoError(err)
}

// TestGetFunctionsByProjectAndIssuer verifies that the same issuer name in two projects never lists the other
// project's functions.
func (suite *GetterTestSuite) TestGetFunctionsByProjectAndIssuer() {
	const namespace = "test-namespace"

	nuclioClientSet := nuclioiofake.NewSimpleClientset(
		suite.newFunction(namespace, "a-issuer-x", "project-a", "issuer-x"),
		suite.newFunction(namespace, "a-issuer-y", "project-a", "issuer-y"),
		suite.newFunction(namespace, "a-no-issuer", "project-a", ""),
		suite.newFunction(namespace, "b-issuer-x", "project-b", "issuer-x"),
	)
	consumer := &Consumer{NuclioClientSet: NewClientWithRetryFromClient(nuclioClientSet)}

	getter, err := NewGetter(suite.logger, nil)
	suite.Require().NoError(err)

	for _, testCase := range []struct {
		name              string
		labels            string
		expectedFunctions []string
	}{
		{
			name: "IssuerInProjectA",
			labels: fmt.Sprintf("%s=project-a,%s=issuer-x",
				common.NuclioResourceLabelKeyProjectName,
				common.NuclioResourceLabelKeyTrustedIssuer),
			expectedFunctions: []string{"a-issuer-x"},
		},
		{
			name: "SameIssuerInProjectB",
			labels: fmt.Sprintf("%s=project-b,%s=issuer-x",
				common.NuclioResourceLabelKeyProjectName,
				common.NuclioResourceLabelKeyTrustedIssuer),
			expectedFunctions: []string{"b-issuer-x"},
		},
		{
			name: "IssuerWithoutMatch",
			labels: fmt.Sprintf("%s=project-b,%s=issuer-y",
				common.NuclioResourceLabelKeyProjectName,
				common.NuclioResourceLabelKeyTrustedIssuer),
		},
		{
			name:              "ProjectOnlyListsAllItsFunctions",
			labels:            fmt.Sprintf("%s=project-a", common.NuclioResourceLabelKeyProjectName),
			expectedFunctions: []string{"a-issuer-x", "a-issuer-y", "a-no-issuer"},
		},
	} {
		suite.Run(testCase.name, func() {
			functions, err := getter.Get(context.Background(), consumer, &platform.GetFunctionsOptions{
				Namespace: namespace,
				Labels:    testCase.labels,
			})
			suite.Require().NoError(err)

			var functionNames []string
			for _, function := range functions {
				functionNames = append(functionNames, function.GetConfig().Meta.Name)
			}
			sort.Strings(functionNames)
			suite.Require().Equal(testCase.expectedFunctions, functionNames)
		})
	}
}

func (suite *GetterTestSuite) newFunction(namespace, name, projectName, issuerName string) *nuclioio.NuclioFunction {
	labels := map[string]string{common.NuclioResourceLabelKeyProjectName: projectName}
	if issuerName != "" {
		labels[common.NuclioResourceLabelKeyTrustedIssuer] = issuerName
	}

	return &nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
	}
}

func TestGetterTestSuite(t *testing.T) {
	suite.Run(t, new(GetterTestSuite))
}
