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
	stderrors "errors"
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

	"github.com/nuclio/errors"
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
	authenticator, err := NewReverseProxyAuthenticator(suite.logger, "", "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeNone}, 0)
	suite.Require().NoError(err)

	recorder := httptest.NewRecorder()
	suite.Require().True(authenticator.Authenticate(recorder, suite.authenticatedRequest("")))
}

// TestModeAPI verifies api mode: valid credential is admitted (with identity headers), invalid/missing is 401.
func (suite *AuthProxyTestSuite) TestModeAPI() {
	stub := suite.newAuthURLStub()
	defer stub.close()

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, 0)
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

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, testSigninURL, auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeBrowser}, 0)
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
		0)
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

	authenticator, err := NewReverseProxyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, 0)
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

		authenticator, err := NewReverseProxyAuthenticator(suite.logger, errorServer.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, 0)
		suite.Require().NoError(err)
		recorder := httptest.NewRecorder()
		suite.Require().False(authenticator.Authenticate(recorder, suite.authenticatedRequest(validToken)))
		suite.Require().Equal(http.StatusUnauthorized, recorder.Code)
	})

	suite.Run("transport error to auth-url", func() {

		// nothing is listening here -> connection refused
		authenticator, err := NewReverseProxyAuthenticator(suite.logger, "http://127.0.0.1:1", "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, 0)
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

			authenticator, err := NewReverseProxyAuthenticator(suite.logger, limitedServer.URL, "", auth.KindIguazioV4, auth.FunctionAuthConfig{Mode: auth.AuthenticationModeAPI}, 1)
			suite.Require().NoError(err)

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
// and that the caller gets 503 once the retries run out.
func (suite *AuthProxyTestSuite) TestAuthURLRetry() {
	for _, testCase := range []struct {
		name                  string
		mode                  auth.AuthenticationMode
		upstreamStatuses      []int // answered in order, the last one repeats
		retryAfterHeader      string
		retries               int
		contextTimeout        time.Duration
		cancelContextAfter    time.Duration
		expectedAdmitted      bool
		expectedStatus        int
		expectedCalls         int
		expectedMinimumWaited time.Duration
	}{
		{
			name:                  "503 then success is admitted",
			mode:                  auth.AuthenticationModeAPI,
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusOK},
			retryAfterHeader:      "1",
			retries:               3,
			expectedAdmitted:      true,
			expectedCalls:         2,
			expectedMinimumWaited: time.Second,
		},
		{
			name:             "503 until retries run out answers 503",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retries:          2,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    3,
		},
		{
			name:             "503 in browser mode answers 503, not a sign-in redirect",
			mode:             auth.AuthenticationModeBrowser,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retries:          1,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "missing Retry-After falls back to one second",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retries:          1,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "unparsable Retry-After falls back to one second",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "soon",
			retries:          1,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    2,
		},
		{
			name:             "context timeout while retrying answers 503",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusServiceUnavailable},
			retryAfterHeader: "1",
			retries:          3,
			contextTimeout:   300 * time.Millisecond,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedCalls:    1,
		},
		{
			name:               "request canceled while retrying is not a 5xx",
			mode:               auth.AuthenticationModeAPI,
			upstreamStatuses:   []int{http.StatusServiceUnavailable},
			retryAfterHeader:   "1",
			retries:            3,
			cancelContextAfter: 300 * time.Millisecond,

			// the client is gone, so nobody reads this response
			expectedStatus: http.StatusUnauthorized,
			expectedCalls:  1,
		},
		{
			name:             "401 is not retried",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusUnauthorized},
			retries:          3,
			expectedStatus:   http.StatusUnauthorized,
			expectedCalls:    1,
		},
		{
			name:             "500 is not retried",
			mode:             auth.AuthenticationModeAPI,
			upstreamStatuses: []int{http.StatusInternalServerError},
			retries:          3,
			expectedStatus:   http.StatusUnauthorized,
			expectedCalls:    1,
		},
	} {
		suite.Run(testCase.name, func() {
			var calls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
				index := min(int(calls.Add(1))-1, len(testCase.upstreamStatuses)-1)
				status := testCase.upstreamStatuses[index]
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
				testCase.retries)
			suite.Require().NoError(err)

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
			if !admitted {
				suite.Require().Equal(testCase.expectedStatus, recorder.Code)
			}
		})
	}
}

// TestMapAuthError verifies how the outcome of the retry loop maps to the error the caller acts on: a timeout and
// exhausted retries stay a ServiceUnavailableError (503), a canceled request does not, and a final result stays as is.
func (suite *AuthProxyTestSuite) TestMapAuthError() {
	expiredContext, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceledContext, cancelCanceled := context.WithCancel(context.Background())
	cancelCanceled()

	unavailableErr := errors.Wrap(&auth.ServiceUnavailableError{}, "Authentication failed")

	for _, testCase := range []struct {
		name                string
		ctx                 context.Context
		err                 error
		retryErr            error
		retries             int
		expectedNil         bool
		expectedError       string
		expectedUnavailable bool
		expectedCanceled    bool
	}{
		{
			name:        "success is returned as is",
			ctx:         context.Background(),
			retries:     1,
			expectedNil: true,
		},
		{
			name:        "a non-503 error is returned as is",
			ctx:         context.Background(),
			err:         errors.New("Invalid credentials"),
			retries:     1,
			expectedNil: true,
		},
		{
			name:                "still 503 after the retries is a 503",
			ctx:                 context.Background(),
			err:                 unavailableErr,
			retries:             3,
			expectedError:       "Auth-url is still unavailable after 3 retries",
			expectedUnavailable: true,
		},
		{
			name:                "retry helper timeout keeps the 503",
			ctx:                 context.Background(),
			err:                 unavailableErr,
			retryErr:            errors.New("Timed out waiting until successful"),
			retries:             2,
			expectedError:       "Failed to authenticate auth-url with retries: Timed out waiting until successful",
			expectedUnavailable: true,
		},
		{
			name:                "context deadline is a 503",
			ctx:                 expiredContext,
			err:                 errors.New("Failed to construct and send identity request"),
			retries:             2,
			expectedError:       "Timed out retrying the auth-url after 2 retries",
			expectedUnavailable: true,
		},
		{
			name:             "canceled request is not a 503",
			ctx:              canceledContext,
			err:              unavailableErr,
			retries:          1,
			expectedError:    "Request was canceled while retrying the auth-url",
			expectedCanceled: true,
		},
	} {
		suite.Run(testCase.name, func() {
			authenticator := &abstractAuthenticator{logger: suite.logger, authURLRetries: 3}

			mappedErr := authenticator.mapAuthError(testCase.ctx, testCase.err, testCase.retryErr, testCase.retries)

			if testCase.expectedNil {
				suite.Require().NoError(mappedErr)
				return
			}
			suite.Require().ErrorContains(mappedErr, testCase.expectedError)

			var unavailableTarget *auth.ServiceUnavailableError
			suite.Require().Equal(testCase.expectedUnavailable, stderrors.As(mappedErr, &unavailableTarget))
			suite.Require().Equal(testCase.expectedCanceled, stderrors.Is(mappedErr, context.Canceled))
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
	authenticator, err := NewAuthOnlyAuthenticator(suite.logger, stub.server.URL, "", auth.KindIguazioV4, nuclioClientSet, kubeClientSet, testNamespace, 0)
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
