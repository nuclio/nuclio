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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	nuclioio "github.com/nuclio/nuclio/pkg/platform/kube/apis/nuclio.io/v1beta1"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioiofake "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned/fake"

	"github.com/nuclio/logger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

const validToken = "valid-token"

// authURLStub stands in for the auth-url: it admits a single valid bearer token and records
// what the sidecar forwarded.
type authURLStub struct {
	server    *httptest.Server
	callCount int
	lastKind  string
}

type AuthProxyTestSuite struct {
	suite.Suite
	logger logger.Logger
}

func (suite *AuthProxyTestSuite) SetupTest() {
	var err error
	suite.logger, err = nucliozap.NewNuclioZapTest("authproxy-test")
	suite.Require().NoError(err)
}

// TestModeNoneAllows verifies none mode admits without calling the auth-url.
// validateConfiguration permits an empty authURL for ModeNone, so the test reflects that.
func (suite *AuthProxyTestSuite) TestModeNoneAllows() {
	authenticator, err := NewReverseProxyAuthenticator(suite.logger, "", "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeNone}, nil, nil)
	suite.Require().NoError(err)

	recorder := httptest.NewRecorder()
	suite.Require().True(authenticator.Authenticate(recorder, suite.authenticatedRequest("")))
}

// TestExternalModeRequiresIssuerConfigReloader verifies external mode cannot be created without a reloader.
func (suite *AuthProxyTestSuite) TestExternalModeRequiresIssuerConfigReloader() {
	_, err := NewReverseProxyAuthenticator(suite.logger,
		"",
		"",
		auth.KindIguazioV4,
		auth.FunctionAuthConfig{Mode: auth.AuthenticationModeExternal},
		nil,
		nil)
	suite.Require().Error(err)
}

// TestModeAPI verifies api mode: valid credential is admitted (with identity headers), invalid/missing is 401.
func (suite *AuthProxyTestSuite) TestModeAPI() {
	stub := suite.newAuthURLStub()
	defer stub.close()

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, nil, nil)
	suite.Require().NoError(err)

	suite.Run("valid is admitted with identity headers", func() {
		request := suite.authenticatedRequest(validToken)
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
		suite.Require().Equal("alice", request.Header.Get(headers.RemoteUser))
		suite.Require().Equal("user-1", request.Header.Get(headers.UserID))
	})

	suite.Run("invalid is rejected with 401", func() {
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest("bad-token")))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})

	suite.Run("missing credential is rejected without an auth-url call", func() {
		callsBefore := stub.callCount
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest("")))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
		suite.Require().Equal(callsBefore, stub.callCount)
	})
}

// TestModeBrowser verifies browser mode redirects (302) to the sign-in URL on failure and admits on success.
func (suite *AuthProxyTestSuite) TestModeBrowser() {
	stub := suite.newAuthURLStub()
	defer stub.close()

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, testSigninURL, auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeBrowser}, nil, nil)
	suite.Require().NoError(err)

	suite.Run("invalid redirects to sign-in with rd", func() {
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest("bad-token")))
		suite.Require().Equal(http.StatusFound, recorder.Code)
		location := recorder.Header().Get("Location")
		suite.Require().Contains(location, "signin.example.com/oauth2/start")
		suite.Require().Contains(location, "rd=")
	})

	suite.Run("valid is admitted", func() {
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)))
	})

	// the DLX preserves the caller's request line when it asks about a scaled-to-zero function, so the
	// rd= target is built from the request as received - no out-of-band URI plumbing
	suite.Run("rd is built from the request line and forwarded host", func() {
		request := suite.authenticatedRequest("bad-token")
		request.Header.Set(headers.ForwardHost, "func.example.com")

		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request))
		suite.Require().Equal(http.StatusFound, recorder.Code)

		redirectTarget, err := url.Parse(recorder.Header().Get("Location"))
		suite.Require().NoError(err)
		suite.Require().Equal("https://func.example.com/some/path?q=1",
			redirectTarget.Query().Get("rd"))
	})
}

// TestModeBasicAuth verifies basicAuth is verified locally, never via the auth-url.
// validateConfiguration permits an empty authURL for ModeBasicAuth, so the test reflects that.
func (suite *AuthProxyTestSuite) TestModeBasicAuth() {
	authenticator, err := NewReverseProxyAuthenticator(suite.logger,
		"",
		"",
		auth.KindIguazioV4,
		auth.FunctionAuthConfig{Mode: auth.AuthenticationModeBasicAuth, BasicAuthUsername: "user", BasicAuthPassword: "pass"},
		nil,
		nil)
	suite.Require().NoError(err)

	suite.Run("valid credentials admitted locally", func() {
		request := suite.authenticatedRequest("")
		request.SetBasicAuth("user", "pass")
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
	})

	suite.Run("invalid credentials rejected with 401", func() {
		request := suite.authenticatedRequest("")
		request.SetBasicAuth("user", "wrong")
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})
}

// TestAuthenticatorKindForwardedAndCannotBypass verifies the caller's kind is forwarded to the auth-url,
// but a forged kind cannot bypass the check because the actual credential is still validated.
func (suite *AuthProxyTestSuite) TestAuthenticatorKindForwardedAndCannotBypass() {
	stub := suite.newAuthURLStub()
	defer stub.close()

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, nil, nil)
	suite.Require().NoError(err)

	suite.Run("kind forwarded on valid credential", func() {
		request := suite.authenticatedRequest(validToken)
		request.Header.Set(headers.IguazioAuthenticatorKind, "sa")
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
		suite.Require().Equal("sa", stub.lastKind)
	})

	suite.Run("forged kind with invalid credential is rejected", func() {
		request := suite.authenticatedRequest("bad-token")
		request.Header.Set(headers.IguazioAuthenticatorKind, "sa")
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})
}

// TestFailClosedOnUpstreamError verifies non-2xx and transport errors from the auth-url fail closed.
func (suite *AuthProxyTestSuite) TestFailClosedOnUpstreamError() {
	suite.Run("non-2xx from auth-url", func() {
		errorServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
			responseWriter.WriteHeader(http.StatusInternalServerError)
		}))
		defer errorServer.Close()

		authenticator, err := NewReverseProxyAuthenticator(suite.logger, errorServer.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, nil, nil)
		suite.Require().NoError(err)
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})

	suite.Run("transport error to auth-url", func() {

		// nothing is listening here -> connection refused
		authenticator, err := NewReverseProxyAuthenticator(suite.logger, "http://127.0.0.1:1", "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, nil, nil)
		suite.Require().NoError(err)
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})
}

// TestUpstreamOverloadDoesNotRejectValidToken when the auth-url sheds load with 503
// the caller holding a valid token must not be told 401 (bad credentials).
func (suite *AuthProxyTestSuite) TestUpstreamOverloadDoesNotRejectValidToken() {
	for _, testCase := range []struct {
		name        string
		capacity    int64 // concurrent auth-url calls admitted, the rest are shed with 503 + Retry-After
		requests    int
		concurrency int
	}{
		{
			name:        "auth-url sheds every call",
			capacity:    0,
			requests:    1,
			concurrency: 1,
		},
		{
			name:        "burst against a limited auth-url",
			capacity:    5,
			requests:    200,
			concurrency: 100,
		},
	} {
		suite.Run(testCase.name, func() {
			var inFlight, shed atomic.Int64
			limitedServer := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
				if inFlight.Add(1) > testCase.capacity {
					inFlight.Add(-1)
					shed.Add(1)
					responseWriter.Header().Set(headers.RetryAfter, "1")
					responseWriter.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				defer inFlight.Add(-1)
				time.Sleep(20 * time.Millisecond)
				responseWriter.WriteHeader(http.StatusOK)
				_, _ = responseWriter.Write([]byte(`{"metadata":{"username":"alice","id":"user-1"}}`))
			}))
			defer limitedServer.Close()

			authenticator, err := NewReverseProxyAuthenticator(suite.logger, limitedServer.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, nil, nil)
			suite.Require().NoError(err)
			setAuthRetryTimeout(authenticator, 1500*time.Millisecond)

			var unauthorized, unavailable, admitted atomic.Int64
			semaphore := make(chan struct{}, testCase.concurrency)
			var waitGroup sync.WaitGroup
			for i := 0; i < testCase.requests; i++ {
				semaphore <- struct{}{}
				waitGroup.Go(func() {
					defer func() { <-semaphore }()
					recorder := httptest.NewRecorder()
					if authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)) {
						admitted.Add(1)
						return
					}
					switch recorder.Code {
					case http.StatusUnauthorized:
						unauthorized.Add(1)
					case http.StatusServiceUnavailable:
						unavailable.Add(1)
					}
				})
			}
			waitGroup.Wait()

			suite.logger.InfoWith("Overload result",
				"shedByAuthURL", shed.Load(),
				"admitted", admitted.Load(),
				"got401", unauthorized.Load(),
				"got503", unavailable.Load())
			suite.Require().Greater(shed.Load(), int64(0), "auth-url never shed, the load is too small to reproduce")
			suite.Require().Zero(unauthorized.Load(), "valid token must never get 401 because the auth-url shed load")
			suite.Require().Equal(int64(testCase.requests), admitted.Load()+unavailable.Load(),
				"every request is either admitted or told 503")
		})
	}
}

// TestAuthURLRetry verifies only a 503 from the auth-url is retried, sleeping its Retry-After (default 1s),
// and that the caller gets 503 once the next wait no longer fits in the retry budget.
func (suite *AuthProxyTestSuite) TestAuthURLRetry() {
	for _, testCase := range []struct {
		name                  string
		mode                  auth.AuthenticationMode
		upstreamStatuses      []int // answered in order, the last one repeats
		upstreamDelay         time.Duration
		retryAfterHeader      string
		retryTimeout          time.Duration
		contextTimeout        time.Duration
		cancelContextAfter    time.Duration
		expectedAdmitted      bool
		expectedStatus        int
		expectedCalls         int
		expectedMinimumWaited time.Duration
		expectedMaximumWaited time.Duration
	}{
		{
			name:                  "503 then success is admitted",
			mode:                  auth.AuthenticationModeAPI,
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusOK},
			retryAfterHeader:      "1",
			retryTimeout:          5 * time.Second,
			expectedAdmitted:      true,
			expectedCalls:         2,
			expectedMinimumWaited: time.Second,
		},
		{
			name:             "503 until the retry budget runs out answers 503",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retryTimeout:     2500 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    3,
		},
		{
			name:             "503 in browser mode answers 503, not a sign-in redirect",
			mode:             auth.AuthenticationModeBrowser,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retryTimeout:     1500 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "missing Retry-After falls back to one second",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryTimeout:     1500 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "unparsable Retry-After falls back to one second",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "soon",
			retryTimeout:     1500 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "context timeout while retrying answers 503",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retryTimeout:     5 * time.Second,
			contextTimeout:   300 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    1,
		},
		{
			name:             "first call hanging until the context timeout answers 503",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusOK},
			upstreamDelay:    time.Second,
			retryTimeout:     5 * time.Second,
			contextTimeout:   200 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    1,
		},
		{
			name:                  "Retry-After 0 retries immediately",
			mode:                  auth.AuthenticationModeAPI,
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusOK},
			retryAfterHeader:      "0",
			retryTimeout:          5 * time.Second,
			expectedAdmitted:      true,
			expectedCalls:         3,
			expectedMaximumWaited: 900 * time.Millisecond,
		},
		{
			name:               "request canceled while retrying is not a 5xx",
			mode:               auth.AuthenticationModeAPI,
			upstreamStatuses:   []int{http.StatusServiceUnavailable},
			retryAfterHeader:   "1",
			retryTimeout:       5 * time.Second,
			cancelContextAfter: 300 * time.Millisecond,

			// the client is gone, so nobody reads this response
			expectedStatus: http.StatusUnauthorized,
			expectedCalls:  1,
		},
		{
			name:             "401 is not retried",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusUnauthorized},
			retryTimeout:     5 * time.Second,
			expectedStatus:   http.StatusUnauthorized,
			expectedCalls:    1,
		},
		{
			name:             "500 is not retried",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusInternalServerError},
			retryTimeout:     5 * time.Second,
			expectedStatus:   http.StatusUnauthorized,
			expectedCalls:    1,
		},
	} {
		suite.Run(testCase.name, func() {
			var calls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
				index := min(int(calls.Add(1))-1, len(testCase.upstreamStatuses)-1)
				status := testCase.upstreamStatuses[index]
				time.Sleep(testCase.upstreamDelay)
				if status == http.StatusServiceUnavailable && testCase.retryAfterHeader != "" {
					responseWriter.Header().Set(headers.RetryAfter, testCase.retryAfterHeader)
				}
				responseWriter.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = responseWriter.Write([]byte(`{"metadata":{"username":"alice","id":"user-1"}}`))
				}
			}))
			defer upstream.Close()

			authenticator, err := NewReverseProxyAuthenticator(suite.logger,
				upstream.URL,
				"https://signin.example.com/start",
				auth.KindIguazioV4,
				auth.FunctionAuthConfig{Mode: testCase.mode},
				nil,
				nil)
			suite.Require().NoError(err)
			setAuthRetryTimeout(authenticator, testCase.retryTimeout)

			requestContext, cancel := context.WithCancel(context.Background())
			defer cancel()
			if testCase.contextTimeout > 0 {
				requestContext, cancel = context.WithTimeout(requestContext, testCase.contextTimeout)
				defer cancel()
			}
			if testCase.cancelContextAfter > 0 {
				time.AfterFunc(testCase.cancelContextAfter, cancel)
			}

			recorder := httptest.NewRecorder()
			start := time.Now()
			admitted := authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken).WithContext(requestContext))

			suite.Require().Equal(testCase.expectedAdmitted, admitted)
			suite.Require().Equal(testCase.expectedCalls, int(calls.Load()))
			suite.Require().GreaterOrEqual(time.Since(start), testCase.expectedMinimumWaited)
			if testCase.expectedMaximumWaited > 0 {
				suite.Require().Less(time.Since(start), testCase.expectedMaximumWaited)
			}
			if !admitted {
				suite.Require().Equal(testCase.expectedStatus, recorder.Code)
			}
		})
	}
}

// TestCRDAuthenticatorResolvesFunctionAuthConfig verifies the authOnly provider resolves the mode from the
// target function's CRD (name from header, namespace from startup config).
func (suite *AuthProxyTestSuite) TestCRDAuthenticatorResolvesFunctionAuthConfig() {
	stub := suite.newAuthURLStub()
	defer stub.close()

	const passwordRef = functionconfig.ReferencePrefix + "/spec/triggers/http/attributes/authentication/basicauth/password"

	apiFunction := newHTTPTriggerFunction("api-func", testNamespace, map[string]interface{}{
		"authenticationMode": auth.AuthenticationModeAPI,
	})
	basicAuthFunction := newHTTPTriggerFunction("basic-func", testNamespace, map[string]interface{}{
		"authenticationMode": auth.AuthenticationModeBasicAuth,
		"authentication": map[string]interface{}{
			"basicAuth": map[string]interface{}{"username": "user", "password": "pass"},
		},
	})
	// a basicAuth function whose password is scrubbed: the CRD holds a $ref placeholder and the real
	// value lives in the function's dedicated Secret, which the authenticator must restore before comparing
	scrubbedFunction := newHTTPTriggerFunction("scrubbed-func", testNamespace, map[string]interface{}{
		"authenticationMode": auth.AuthenticationModeBasicAuth,
		"authentication": map[string]interface{}{
			"basicAuth": map[string]interface{}{"username": "user", "password": passwordRef},
		},
	})

	// the function's dedicated Secret holds the real password keyed by the encoded $ref (Data, not
	// StringData, since the fake clientset doesn't convert StringData)
	keyEncoder := functionconfig.NewScrubber(suite.logger, nil, nil)
	functionSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nuclio-scrubbed-func",
			Namespace: testNamespace,
			Labels:    map[string]string{common.NuclioResourceLabelKeyFunctionName: "scrubbed-func"},
		},
		Data: map[string][]byte{
			keyEncoder.EncodeSecretKey(passwordRef): []byte("s3cret"),
		},
	}

	kubeClientSet := kubeclient.NewClientWithRetryFromClient(k8sfake.NewClientset(functionSecret))
	nuclioClientSet := nuclioiofake.NewSimpleClientset(apiFunction, basicAuthFunction, scrubbedFunction)
	authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, testIssuerConfigMapPrefix, nil)
	suite.Require().NoError(err)

	suite.Run("api function resolved and valid credential admitted", func() {
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, suite.authenticatedRequestFor(validToken, "api-func")))
	})

	suite.Run("basicAuth function resolved and verified locally", func() {
		request := suite.authenticatedRequestFor("", "basic-func")
		request.SetBasicAuth("user", "pass")
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
	})

	suite.Run("scrubbed basicAuth password restored from secret and verified", func() {
		request := suite.authenticatedRequestFor("", "scrubbed-func")
		request.SetBasicAuth("user", "s3cret")
		recorder := httptest.NewRecorder()
		suite.Require().True(authenticator.Authenticate(recorder, request))
	})

	suite.Run("scrubbed basicAuth rejects wrong password", func() {
		request := suite.authenticatedRequestFor("", "scrubbed-func")
		request.SetBasicAuth("user", "wrong")
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, request))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})

	suite.Run("missing target function header fails closed", func() {
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)))
		suite.Require().Equal(http.StatusForbidden, recorder.Code)
	})

	suite.Run("unknown function fails closed", func() {
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequestFor(validToken, "does-not-exist")))
		suite.Require().Equal(http.StatusForbidden, recorder.Code)
	})
}

// TestRejectBearer verifies a rejected external request is answered with 401, a bearer challenge and an empty body.
func (suite *AuthProxyTestSuite) TestRejectBearer() {
	abstract, err := newAbstractAuthenticator(suite.logger, "", "", auth.KindIguazioV4, nil)
	suite.Require().NoError(err)

	recorder := httptest.NewRecorder()
	abstract.rejectBearer(recorder)

	suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	suite.Require().Equal("Bearer", recorder.Header().Get("WWW-Authenticate"))
	suite.Require().Empty(recorder.Body.String())
}

func (s *authURLStub) close() {
	s.server.Close()
}

func (suite *AuthProxyTestSuite) newAuthURLStub() *authURLStub {
	stub := &authURLStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		stub.callCount++
		stub.lastKind = request.Header.Get(headers.IguazioAuthenticatorKind)

		// admit only the actual valid credential, regardless of the declared authenticator kind
		if request.Header.Get(headers.AuthorizationHeader) == "Bearer "+validToken {
			responseWriter.WriteHeader(http.StatusOK)
			_, _ = responseWriter.Write([]byte(`{"metadata":{"username":"alice","id":"user-1"}}`))
			return
		}
		responseWriter.WriteHeader(http.StatusUnauthorized)
	}))
	return stub
}

// setAuthRetryTimeout overrides the 503 retry budget the authenticator's auth client starts with by default.
func setAuthRetryTimeout(authenticator Authenticator, retryTimeout time.Duration) {
	authClient := authenticator.(*reverseProxyAuthenticator).auth
	authClient.(interface{ GetConfig() *auth.Config }).GetConfig().Iguazio.RetryTimeout = retryTimeout
}

func (suite *AuthProxyTestSuite) authenticatedRequest(token string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "http://function.nuclio/some/path?q=1", nil)
	if token != "" {
		request.Header.Set(headers.AuthorizationHeader, "Bearer "+token)
	}
	return request
}

func (suite *AuthProxyTestSuite) authenticatedRequestFor(token, funcName string) *http.Request {
	request := suite.authenticatedRequest(token)
	request.Header.Set(headers.TargetFunctionName, funcName)
	return request
}

// newHTTPTriggerFunction builds a NuclioFunction whose only HTTP trigger carries the given attributes.
func newHTTPTriggerFunction(name, namespace string, attrs map[string]interface{}) *nuclioio.NuclioFunction {
	return &nuclioio.NuclioFunction{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: functionconfig.Spec{
			Triggers: map[string]functionconfig.Trigger{
				"http": {Kind: "http", Attributes: attrs},
			},
		},
	}
}

func TestAuthProxyTestSuite(t *testing.T) {
	suite.Run(t, new(AuthProxyTestSuite))
}
