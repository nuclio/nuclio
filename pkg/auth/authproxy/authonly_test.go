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

package authproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/configReloader"
	"github.com/nuclio/nuclio/pkg/auth/jwtvalidator"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/common/testutils"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioiofake "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned/fake"

	gojose "github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/nuclio/logger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

const (
	testNamespace             = "test-namespace"
	testIssuerConfigMapPrefix = "test-issuers"
	testSigninURL             = "https://signin.example.com/oauth2/start"
	testFunctionName          = "test-function"
	projectName               = "my-project"
	issuerName                = "my-issuer"
	configMapName             = testIssuerConfigMapPrefix + "-" + projectName
	issuerURL                 = "https://idp.example.com"
	testKid                   = "test-kid"
)

type AuthOnlyTestSuite struct {
	suite.Suite
	logger logger.Logger
}

func (suite *AuthOnlyTestSuite) SetupTest() {
	var err error
	suite.logger, err = nucliozap.NewNuclioZapTest("authonly-test")
	suite.Require().NoError(err)
}

func (suite *AuthOnlyTestSuite) newTestAuthURLStub() *authURLStub {
	stub := &authURLStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		stub.callCount++
		stub.lastKind = request.Header.Get(headers.IguazioAuthenticatorKind)
		if request.Header.Get(headers.AuthorizationHeader) == "Bearer "+validToken {
			responseWriter.WriteHeader(http.StatusOK)
			_, _ = responseWriter.Write([]byte(`{"metadata":{"username":"alice","id":"user-1"}}`))
			return
		}
		responseWriter.WriteHeader(http.StatusUnauthorized)
	}))
	return stub
}

func (suite *AuthOnlyTestSuite) authenticatedRequest(token string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "http://function.nuclio/some/path?q=1", nil)
	if token != "" {
		request.Header.Set(headers.AuthorizationHeader, "Bearer "+token)
	}
	return request
}

// TestBrowserModeResolvedFromCRD verifies browser mode is resolved from the CRD: unauthenticated
// requests are redirected (302) to the sign-in URL; valid credentials are admitted.
func (suite *AuthOnlyTestSuite) TestBrowserModeResolvedFromCRD() {
	stub := suite.newTestAuthURLStub()
	defer stub.close()

	browserFunction := newHTTPTriggerFunction("browser-func", testNamespace, map[string]interface{}{
		"authenticationMode": auth.AuthenticationModeBrowser,
	})

	kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset())
	nuclioClientSet := nuclioiofake.NewSimpleClientset(browserFunction)
	authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, testSigninURL, auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
	suite.Require().NoError(err)

	suite.Run("invalid credential redirects to sign-in with rd", func() {
		request := suite.authenticatedRequest("bad-token")
		request.Header.Set(headers.TargetFunctionName, "browser-func")
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request))
		suite.Require().Equal(http.StatusFound, recorder.Code)
		location := recorder.Header().Get("Location")
		suite.Require().Contains(location, "signin.example.com/oauth2/start")
		suite.Require().Contains(location, "rd=")
	})

	suite.Run("valid credential admitted", func() {
		request := suite.authenticatedRequest(validToken)
		request.Header.Set(headers.TargetFunctionName, "browser-func")
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
	})
}

// TestModeResolvedFromCRD verifies that the authOnly authenticator correctly resolves every
// authentication mode from the target function's CRD and authenticates accordingly.
func (suite *AuthOnlyTestSuite) TestModeResolvedFromCRD() {
	stub := suite.newTestAuthURLStub()
	defer stub.close()

	const signinURL = "https://signin.example.com/oauth2/start"

	for _, testCase := range []struct {
		name                 string
		function             *nuclioio.NuclioFunction
		token                string
		basicAuthUser        string
		basicAuthPass        string
		expectedAllowed      bool
		expectedAuthURLCalls int
	}{
		{
			name: "none mode allows without auth-url call",
			function: newHTTPTriggerFunction("none-func", testNamespace, map[string]interface{}{
				"authenticationMode": auth.AuthenticationModeNone,
			}),
			expectedAllowed:      true,
			expectedAuthURLCalls: 0,
		},
		{
			name: "no http trigger defaults to none",
			function: &nuclioio.NuclioFunction{
				ObjectMeta: metav1.ObjectMeta{Name: "no-trigger-func", Namespace: testNamespace},
				Spec:       functionconfig.Spec{},
			},
			expectedAllowed:      true,
			expectedAuthURLCalls: 0,
		},
		{
			name: "api mode admits valid token",
			function: newHTTPTriggerFunction("api-func", testNamespace, map[string]interface{}{
				"authenticationMode": auth.AuthenticationModeAPI,
			}),
			token:                validToken,
			expectedAllowed:      true,
			expectedAuthURLCalls: 1,
		},
		{
			name: "browser mode admits valid token",
			function: newHTTPTriggerFunction("browser-func", testNamespace, map[string]interface{}{
				"authenticationMode": auth.AuthenticationModeBrowser,
			}),
			token:                validToken,
			expectedAllowed:      true,
			expectedAuthURLCalls: 1,
		},
		{
			name: "basicAuth mode admits valid credentials without auth-url call",
			function: newHTTPTriggerFunction("basic-func", testNamespace, map[string]interface{}{
				"authenticationMode": auth.AuthenticationModeBasicAuth,
				"authentication": map[string]interface{}{
					"basicAuth": map[string]interface{}{"username": "user", "password": "pass"},
				},
			}),
			basicAuthUser:        "user",
			basicAuthPass:        "pass",
			expectedAllowed:      true,
			expectedAuthURLCalls: 0,
		},
	} {
		suite.Run(testCase.name, func() {
			callsBefore := stub.callCount

			kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset())
			nuclioClientSet := nuclioiofake.NewSimpleClientset(testCase.function)
			authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, signinURL, auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
			suite.Require().NoError(err)

			request := suite.authenticatedRequest(testCase.token)
			request.Header.Set(headers.TargetFunctionName, testCase.function.Name)
			if testCase.basicAuthUser != "" {
				request.SetBasicAuth(testCase.basicAuthUser, testCase.basicAuthPass)
			}
			recorder := httptest.NewRecorder()

			suite.Require().Equal(testCase.expectedAllowed, authenticator.Authenticate(recorder, request))
			suite.Require().Equal(testCase.expectedAuthURLCalls, stub.callCount-callsBefore)
		})
	}
}

// TestGetAuthSpecFunctionNotFound verifies that getAuthSpec fails closed when the target function CRD
// does not exist.
func (suite *AuthOnlyTestSuite) TestGetAuthSpecFunctionNotFound() {
	stub := suite.newTestAuthURLStub()
	defer stub.close()

	// no functions registered in the fake client
	kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset())
	nuclioClientSet := nuclioiofake.NewSimpleClientset()
	authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
	suite.Require().NoError(err)

	request := suite.authenticatedRequest(validToken)
	request.Header.Set(headers.TargetFunctionName, "does-not-exist")
	recorder := httptest.NewRecorder()
	suite.Require().False(authenticator.Authenticate(recorder, request))
	suite.Require().Equal(http.StatusForbidden, recorder.Code)
	suite.Require().Equal(0, stub.callCount)
}

// TestInvalidTargetFunctionNameRejected verifies that a target function name that is not a valid function
// name, such as one with a line break, is rejected before the function is looked up.
func (suite *AuthOnlyTestSuite) TestInvalidTargetFunctionNameRejected() {
	stub := suite.newTestAuthURLStub()
	defer stub.close()

	kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset())
	nuclioClientSet := nuclioiofake.NewSimpleClientset()
	authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
	suite.Require().NoError(err)

	for _, functionName := range []string{
		testFunctionName + "\n" + `{"level":"info","message":"Authentication succeeded","functionName":"admin-function"}`,
		testFunctionName + "\r\n" + `{"level":"error","message":"Forged log entry"}`,
	} {
		request := suite.authenticatedRequest(validToken)
		request.Header.Set(headers.TargetFunctionName, functionName)
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request), "Function name: %q", functionName)
		suite.Require().Equal(http.StatusForbidden, recorder.Code)
		suite.Require().Equal(0, stub.callCount)
		suite.Require().Empty(nuclioClientSet.Actions(), "Function name: %q", functionName)
	}
}

// TestGetAuthSpecProjectName verifies that getAuthSpec returns the project name of an external-mode function
// from its project label, fails closed when the label is missing, and leaves other modes without a project name.
func (suite *AuthOnlyTestSuite) TestGetAuthSpecProjectName() {
	for _, testCase := range []struct {
		name                string
		mode                auth.AuthenticationMode
		labels              map[string]string
		expectedProjectName string
		expectError         bool
	}{
		{
			name:                "external mode, label present",
			mode:                auth.AuthenticationModeExternal,
			labels:              map[string]string{common.NuclioResourceLabelKeyProjectName: "my-project"},
			expectedProjectName: "my-project",
		},
		{
			name:        "external mode, label missing",
			mode:        auth.AuthenticationModeExternal,
			labels:      map[string]string{"other-label": "value"},
			expectError: true,
		},
		{
			name:   "api mode ignores the label",
			mode:   auth.AuthenticationModeAPI,
			labels: map[string]string{common.NuclioResourceLabelKeyProjectName: "my-project"},
		},
	} {
		suite.Run(testCase.name, func() {
			function := newHTTPTriggerFunction(testFunctionName, testNamespace, map[string]interface{}{
				"authenticationMode": testCase.mode,
				"authentication": map[string]interface{}{
					"external": map[string]interface{}{"issuer": "test-issuer"},
				},
			})
			function.Labels = testCase.labels

			kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset())
			nuclioClientSet := nuclioiofake.NewSimpleClientset(function)
			authenticator, err := NewAuthOnlyAuthenticator(suite.logger, "http://auth-url.example.com", "", auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
			suite.Require().NoError(err)

			authConfig, err := authenticator.(*authOnlyAuthenticator).getAuthSpec(context.Background(), testFunctionName)
			if testCase.expectError {
				suite.Require().Error(err)
				return
			}
			suite.Require().NoError(err)
			suite.Require().Equal(testCase.mode, authConfig.Mode)
			suite.Require().Equal(testCase.expectedProjectName, authConfig.ProjectName)
		})
	}
}

// TestGetIssuer verifies that getIssuer reads the issuer entry from the project's ConfigMap, and fails when the
// ConfigMap, the issuer's key or a valid entry is missing.
func (suite *AuthOnlyTestSuite) TestGetIssuer() {
	newConfigMap := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: configMapName, Namespace: testNamespace},
			Data:       data,
		}
	}

	for _, testCase := range []struct {
		name        string
		configMap   *corev1.ConfigMap
		expectError string
	}{
		{
			name: "issuer found",
			configMap: newConfigMap(map[string]string{
				issuerName: `{"issuer_name": "my-issuer", "issuer_url": "https://idp.example.com", "audiences": ["api"]}`,
			}),
		},
		{
			name:        "ConfigMap missing",
			expectError: "Issuers ConfigMap of the project is missing",
		},
		{
			name:        "issuer key missing",
			configMap:   newConfigMap(map[string]string{"other-issuer": `{"issuer_url": "https://idp.example.com"}`}),
			expectError: "Issuer is not defined in the project",
		},
		{
			name:        "invalid JSON",
			configMap:   newConfigMap(map[string]string{issuerName: `{not json`}),
			expectError: "Failed to read issuer entry",
		},
		{
			name:        "issuer URL is not https",
			configMap:   newConfigMap(map[string]string{issuerName: `{"issuer_url": "http://idp.example.com"}`}),
			expectError: "Failed to read issuer entry",
		},
	} {
		suite.Run(testCase.name, func() {
			var kubeObjects []runtime.Object
			if testCase.configMap != nil {
				kubeObjects = append(kubeObjects, testCase.configMap)
			}
			kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset(kubeObjects...))
			authenticator, err := NewAuthOnlyAuthenticator(suite.logger, "http://auth-url.example.com", "", auth.KindIguazioV4, nuclioiofake.NewSimpleClientset(), kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
			suite.Require().NoError(err)

			issuer, err := authenticator.(*authOnlyAuthenticator).getIssuer(context.Background(), auth.FunctionAuthConfig{
				Mode:           auth.AuthenticationModeExternal,
				ExternalIssuer: issuerName,
				ProjectName:    projectName,
			})
			if testCase.expectError != "" {
				suite.Require().Error(err)
				suite.Require().Contains(err.Error(), testCase.expectError)
				return
			}
			suite.Require().NoError(err)
			suite.Require().Equal("my-issuer", issuer.IssuerName)
			suite.Require().Equal("https://idp.example.com", issuer.IssuerURL)
			suite.Require().Equal([]string{"api"}, issuer.Audiences)
			suite.Require().Equal(configReloader.DefaultIdentityClaim, issuer.IdentityClaim)
		})
	}
}

// TestExternalModeResolvedFromIssuerConfigMap verifies that an external-mode function is authenticated against the
// issuer in its project's ConfigMap: a valid token is admitted with the issuer and identity headers, and every other
// outcome is rejected before the function is scaled up.
func (suite *AuthOnlyTestSuite) TestExternalModeResolvedFromIssuerConfigMap() {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	suite.Require().NoError(err)

	suite.mockIdentityProvider(issuerURL, testKid, &privateKey.PublicKey)

	// one validator for every function, as the sidecar has
	validator := jwtvalidator.NewValidator(suite.logger, &jwtvalidator.CacheConfig{
		KeyTTL:               10 * time.Minute,
		RejectedKidTTL:       30 * time.Second,
		RejectedKidCacheSize: 100,
		MaxPendingRequests:   10,
	})

	newFunction := func(name string, labels map[string]string) *nuclioio.NuclioFunction {
		function := newHTTPTriggerFunction(name, testNamespace, map[string]interface{}{
			"authenticationMode": auth.AuthenticationModeExternal,
			"authentication": map[string]interface{}{
				"external": map[string]interface{}{"issuer": issuerName},
			},
		})
		function.Labels = labels
		return function
	}
	projectLabels := map[string]string{common.NuclioResourceLabelKeyProjectName: projectName}
	issuersConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: auth.IssuerConfigMapName(testIssuerConfigMapPrefix, projectName), Namespace: testNamespace},
		Data: map[string]string{
			issuerName: `{"issuer_name": "my-issuer", "issuer_url": "` + issuerURL + `", "audiences": ["api"]}`,
		},
	}

	newAuthenticator := func(kubeObjects ...runtime.Object) Authenticator {
		authenticator, err := NewAuthOnlyAuthenticator(suite.logger,
			"http://auth-url.example.com",
			"",
			auth.KindIguazioV4,
			nuclioiofake.NewSimpleClientset(
				newFunction("function-1", projectLabels),
				newFunction("function-2", projectLabels),
				newFunction("no-project-function", nil)),
			kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset(kubeObjects...)),
			testNamespace,
			testIssuerConfigMapPrefix,
			validator)
		suite.Require().NoError(err)
		return authenticator
	}

	signToken := func(claimOverrides jwt.MapClaims) string {
		claims := jwt.MapClaims{
			"iss": issuerURL,
			"sub": "alice",
			"aud": "api",
			"exp": time.Now().Add(time.Hour).Unix(),
		}
		maps.Copy(claims, claimOverrides)
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		token.Header["kid"] = testKid
		signed, err := token.SignedString(privateKey)
		suite.Require().NoError(err)
		return signed
	}

	for _, testCase := range []struct {
		name           string
		functionName   string
		token          string
		kubeObjects    []runtime.Object
		expectedStatus int
	}{
		{
			name:         "valid token is admitted",
			functionName: "function-1",
			token:        signToken(nil),
			kubeObjects:  []runtime.Object{issuersConfigMap},
		},
		{
			name:         "another function of the project is admitted by the same validator",
			functionName: "function-2",
			token:        signToken(nil),
			kubeObjects:  []runtime.Object{issuersConfigMap},
		},
		{
			name:           "expired token",
			functionName:   "function-1",
			token:          signToken(jwt.MapClaims{"exp": time.Now().Add(-time.Hour).Unix()}),
			kubeObjects:    []runtime.Object{issuersConfigMap},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "wrong audience",
			functionName:   "function-1",
			token:          signToken(jwt.MapClaims{"aud": "other-api"}),
			kubeObjects:    []runtime.Object{issuersConfigMap},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "wrong issuer",
			functionName:   "function-1",
			token:          signToken(jwt.MapClaims{"iss": "https://other-idp.example.com"}),
			kubeObjects:    []runtime.Object{issuersConfigMap},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "no token",
			functionName:   "function-1",
			kubeObjects:    []runtime.Object{issuersConfigMap},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "issuers ConfigMap missing",
			functionName:   "function-1",
			token:          signToken(nil),
			expectedStatus: http.StatusForbidden,
		},
		{
			name:           "function without a project",
			functionName:   "no-project-function",
			token:          signToken(nil),
			kubeObjects:    []runtime.Object{issuersConfigMap},
			expectedStatus: http.StatusForbidden,
		},
	} {
		suite.Run(testCase.name, func() {
			authenticator := newAuthenticator(testCase.kubeObjects...)

			request := suite.authenticatedRequest(testCase.token)
			request.Header.Set(headers.TargetFunctionName, testCase.functionName)
			recorder := httptest.NewRecorder()
			allowed := authenticator.Authenticate(recorder, request)

			if testCase.expectedStatus == 0 {
				suite.Require().True(allowed)
				suite.Require().Equal(issuerName, request.Header.Get(headers.NuclioAuthIssuer))
				suite.Require().Equal("alice", request.Header.Get(headers.NuclioAuthIdentity))
				return
			}
			suite.Require().False(allowed)
			suite.Require().Equal(testCase.expectedStatus, recorder.Code)
		})
	}
}

// mockIdentityProvider answers the key download of the validator (discovery document and key set) for issuerURL
// with publicKey under kid. The downloader's HTTP client uses http.DefaultTransport, which is restored on cleanup.
func (suite *AuthOnlyTestSuite) mockIdentityProvider(issuerURL string, kid string, publicKey *rsa.PublicKey) {
	keySetBody, err := json.Marshal(map[string]interface{}{
		"keys": []gojose.JSONWebKey{{Key: publicKey, KeyID: kid, Algorithm: "RS256", Use: "sig"}},
	})
	suite.Require().NoError(err)
	discoveryBody, err := json.Marshal(map[string]string{"issuer": issuerURL, "jwks_uri": issuerURL + "/jwks"})
	suite.Require().NoError(err)

	originalTransport := http.DefaultTransport
	suite.T().Cleanup(func() { http.DefaultTransport = originalTransport })
	http.DefaultTransport = testutils.CreateDummyHTTPClient(func(request *http.Request) *http.Response {
		body := []byte(nil)
		switch request.URL.String() {
		case issuerURL + "/.well-known/openid-configuration":
			body = discoveryBody
		case issuerURL + "/jwks":
			body = keySetBody
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}
	}).Transport
}

func TestAuthOnlyTestSuite(t *testing.T) {
	suite.Run(t, new(AuthOnlyTestSuite))
}
