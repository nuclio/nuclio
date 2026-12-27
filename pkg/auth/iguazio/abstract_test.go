//go:build test_unit

/*
Copyright 2025 The Nuclio Authors.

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

package iguazio

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	authpkg "github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common/headers"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
)

type AbstractAuthTestSuite struct {
	suite.Suite
	logger logger.Logger
}

func (suite *AbstractAuthTestSuite) SetupTest() {
	var err error
	suite.logger, err = nucliozap.NewNuclioZapTest("iguazio-auth")
	suite.Require().NoError(err)
}

func (suite *AbstractAuthTestSuite) TestBuildIdentityRequest() {
	authConfig := authpkg.NewConfig(authpkg.KindIguazio)
	authConfig.Iguazio.VerificationURL = "http://somewhere.local/identity/self"
	authConfig.Iguazio.VerificationMethod = http.MethodPost

	// Ensure authConfig is valid
	suite.Require().NotNil(authConfig)
	suite.Require().NotEmpty(authConfig.Iguazio.VerificationURL)

	// Initialize authInstance
	authInstance := NewAbstractAuth(suite.logger, authConfig, nil)
	tests := []struct {
		name           string
		authParams     *AuthParameters
		expectedMethod string
		expectedURL    string
		expectedHeader map[string]string
	}{
		{
			name: "WithAuthHeaderAndCookies",
			authParams: NewAuthParameters(
				context.Background(),
				"Bearer test-token",
				"_oauth2_proxy=session-cookie",
				"http://somewhere.local/identity/self",
				false,
			),
			expectedMethod: http.MethodPost,
			expectedURL:    "http://somewhere.local/identity/self",
			expectedHeader: map[string]string{
				headers.AuthorizationHeader: "Bearer test-token",
				"Cookie":                    "_oauth2_proxy=session-cookie",
			},
		},
		{
			name: "WithAuthHeaderOnly",
			authParams: NewAuthParameters(
				context.Background(),
				"Bearer test-token",
				"",
				"http://somewhere.local/identity/self",
				false,
			),
			expectedMethod: http.MethodPost,
			expectedURL:    "http://somewhere.local/identity/self",
			expectedHeader: map[string]string{
				headers.AuthorizationHeader: "Bearer test-token",
			},
		},
		{
			name: "WithCookiesOnly",
			authParams: NewAuthParameters(
				context.Background(),
				"",
				"_oauth2_proxy=session-cookie",
				"http://somewhere.local/identity/self",
				false,
			),
			expectedMethod: http.MethodPost,
			expectedURL:    "http://somewhere.local/identity/self",
			expectedHeader: map[string]string{
				"Cookie": "_oauth2_proxy=session-cookie",
			},
		},
		{
			name: "WithoutAuthHeaderAndCookies",
			authParams: NewAuthParameters(
				context.Background(),
				"",
				"",
				"http://somewhere.local/identity/self",
				false,
			),
			expectedMethod: http.MethodPost,
			expectedURL:    "http://somewhere.local/identity/self",
			expectedHeader: map[string]string{},
		},
		{
			name: "WithMultipleCookies",
			authParams: NewAuthParameters(
				context.Background(),
				"Bearer test-token",
				"_oauth2_proxy=oauth2-cookie-value; session=session-cookie-value",
				"http://somewhere.local/identity/self",
				false,
			),
			expectedMethod: http.MethodPost,
			expectedURL:    "http://somewhere.local/identity/self",
			expectedHeader: map[string]string{
				headers.AuthorizationHeader: "Bearer test-token",
				"Cookie":                    "_oauth2_proxy=oauth2-cookie-value; session=session-cookie-value",
			},
		},
	}

	for _, testCase := range tests {
		suite.Run(testCase.name, func() {
			// Call buildIdentityRequest and check for errors
			req, err := authInstance.buildIdentityRequest(testCase.authParams)
			suite.Require().NoError(err)
			suite.Require().NotNil(req)

			// Validate request properties
			suite.Require().Equal(testCase.expectedMethod, req.Method)
			suite.Require().Equal(testCase.expectedURL, req.URL.String())

			for key, value := range testCase.expectedHeader {
				suite.Require().Equal(value, req.Header.Get(key))
			}
		})
	}
}

func (suite *AbstractAuthTestSuite) TestServiceUnavailableErrorFromResponse() {
	noDelay := time.Duration(0)
	threeSecondDelay := 3 * time.Second

	for _, testCase := range []struct {
		name               string
		retryAfterHeader   string
		setHeader          bool
		expectedRetryAfter *time.Duration
	}{
		{name: "missing header", expectedRetryAfter: nil},
		{name: "seconds", setHeader: true, retryAfterHeader: "3", expectedRetryAfter: &threeSecondDelay},
		{name: "zero is an immediate retry", setHeader: true, retryAfterHeader: "0", expectedRetryAfter: &noDelay},
		{name: "surrounding whitespace", setHeader: true, retryAfterHeader: " 3 ", expectedRetryAfter: &threeSecondDelay},
		{name: "negative", setHeader: true, retryAfterHeader: "-1", expectedRetryAfter: nil},
		{name: "http date form is not supported", setHeader: true, retryAfterHeader: "Wed, 21 Oct 2026 07:28:00 GMT", expectedRetryAfter: nil},
		{name: "not a number", setHeader: true, retryAfterHeader: "soon", expectedRetryAfter: nil},
		{name: "empty", setHeader: true, retryAfterHeader: "", expectedRetryAfter: nil},
	} {
		suite.Run(testCase.name, func() {
			response := &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}
			if testCase.setHeader {
				response.Header.Set(headers.RetryAfter, testCase.retryAfterHeader)
			}

			err := ServiceUnavailableErrorFromResponse(response)

			var unavailableErr *authpkg.ServiceUnavailableError
			suite.Require().ErrorAs(err, &unavailableErr)
			suite.Require().Equal(testCase.expectedRetryAfter, unavailableErr.RetryAfter)
		})
	}
}

// TestAuthenticateRetry verifies only a 503 from the identity service is retried, waiting its Retry-After,
// and that a deadline stays a 503 while a cancellation does not.
func (suite *AbstractAuthTestSuite) TestAuthenticateRetry() {
	for _, testCase := range []struct {
		name               string
		upstreamStatuses   []int // answered in order, the last one repeats
		upstreamDelay      time.Duration
		retryAfterHeader   string
		retryTimeout       time.Duration
		contextTimeout     time.Duration
		cancelContextAfter time.Duration

		expectedCalls         int
		expectedUnavailable   bool
		expectedCanceled      bool
		expectedErrorContains string
		expectedMinimumWaited time.Duration
		expectedMaximumWaited time.Duration
	}{
		{
			name:                  "503 then success",
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusOK},
			retryAfterHeader:      "1",
			retryTimeout:          5 * time.Second,
			expectedCalls:         2,
			expectedMinimumWaited: time.Second,
		},
		{
			name:                  "503 until the retry timeout expires",
			upstreamStatuses:      []int{http.StatusServiceUnavailable},
			retryAfterHeader:      "1",
			retryTimeout:          1500 * time.Millisecond,
			expectedCalls:         2,
			expectedUnavailable:   true,
			expectedErrorContains: "still unavailable after 2 retries",
			expectedMinimumWaited: 1400 * time.Millisecond,
			expectedMaximumWaited: 1900 * time.Millisecond,
		},
		{
			name:                  "zero retry timeout never retries",
			upstreamStatuses:      []int{http.StatusServiceUnavailable},
			retryTimeout:          0,
			expectedCalls:         1,
			expectedUnavailable:   true,
			expectedErrorContains: "still unavailable after 1 retries",
		},
		{
			name:                  "Retry-After 0 retries immediately",
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusOK},
			retryAfterHeader:      "0",
			retryTimeout:          1500 * time.Millisecond,
			expectedCalls:         2,
			expectedMaximumWaited: 900 * time.Millisecond,
		},
		{
			name:                  "missing Retry-After waits the default",
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusOK},
			retryTimeout:          1500 * time.Millisecond,
			expectedCalls:         2,
			expectedMinimumWaited: 1 * time.Second,
		},
		{
			name:                  "401 is not retried",
			upstreamStatuses:      []int{http.StatusUnauthorized},
			retryTimeout:          5 * time.Second,
			expectedCalls:         1,
			expectedErrorContains: "Authentication failed",
		},
		{
			name:                  "503 then 401 is returned as is",
			upstreamStatuses:      []int{http.StatusServiceUnavailable, http.StatusUnauthorized},
			retryAfterHeader:      "0",
			retryTimeout:          5 * time.Second,
			expectedCalls:         2,
			expectedErrorContains: "Authentication failed",
		},
		{
			name:                  "context timeout while waiting is a 503",
			upstreamStatuses:      []int{http.StatusServiceUnavailable},
			retryAfterHeader:      "1",
			retryTimeout:          5 * time.Second,
			contextTimeout:        200 * time.Millisecond,
			expectedCalls:         1,
			expectedUnavailable:   true,
			expectedErrorContains: "Timed out waiting for the identity service",
			expectedMaximumWaited: 900 * time.Millisecond,
		},
		{
			name:                  "first call hanging until the context timeout is a 503",
			upstreamStatuses:      []int{http.StatusOK},
			upstreamDelay:         time.Second,
			retryTimeout:          5 * time.Second,
			contextTimeout:        200 * time.Millisecond,
			expectedCalls:         1,
			expectedUnavailable:   true,
			expectedErrorContains: "Timed out waiting for the identity service",
		},
		{
			name:                  "first call hanging until the request is canceled is not a 503",
			upstreamStatuses:      []int{http.StatusOK},
			upstreamDelay:         time.Second,
			retryTimeout:          5 * time.Second,
			cancelContextAfter:    200 * time.Millisecond,
			expectedCalls:         1,
			expectedCanceled:      true,
			expectedErrorContains: "canceled",
		},
		{
			name:                  "request canceled while waiting is not a 503",
			upstreamStatuses:      []int{http.StatusServiceUnavailable},
			retryAfterHeader:      "1",
			retryTimeout:          5 * time.Second,
			cancelContextAfter:    200 * time.Millisecond,
			expectedCalls:         1,
			expectedCanceled:      true,
			expectedErrorContains: "canceled",
			expectedMaximumWaited: 900 * time.Millisecond,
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
			}))
			defer upstream.Close()

			authConfig := authpkg.NewConfig(authpkg.KindIguazioV4)
			authConfig.Iguazio.VerificationURL = upstream.URL
			authConfig.Iguazio.VerificationMethod = http.MethodGet
			authConfig.Iguazio.RetryTimeout = testCase.retryTimeout
			authInstance := NewAbstractAuth(suite.logger, authConfig, &stubAuthenticator{verificationURL: upstream.URL})

			requestContext, cancel := context.WithCancel(context.Background())
			defer cancel()
			if testCase.contextTimeout > 0 {
				requestContext, cancel = context.WithTimeout(requestContext, testCase.contextTimeout)
				defer cancel()
			}
			if testCase.cancelContextAfter > 0 {
				time.AfterFunc(testCase.cancelContextAfter, cancel)
			}
			request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(requestContext)

			start := time.Now()
			session, err := authInstance.Authenticate(request, nil)
			waited := time.Since(start)

			suite.Require().Equal(testCase.expectedCalls, int(calls.Load()))
			suite.Require().GreaterOrEqual(waited, testCase.expectedMinimumWaited)
			if testCase.expectedMaximumWaited > 0 {
				suite.Require().Less(waited, testCase.expectedMaximumWaited)
			}

			if testCase.expectedErrorContains == "" {
				suite.Require().NoError(err)
				suite.Require().NotNil(session)
				return
			}
			suite.Require().ErrorContains(err, testCase.expectedErrorContains)
			suite.Require().Equal(testCase.expectedUnavailable, authpkg.IsServiceUnavailableError(err))
			suite.Require().Equal(testCase.expectedCanceled, errors.Is(err, context.Canceled))
		})
	}
}

// TestMiddlewareStatus verifies an overloaded identity service answers 503 and a rejected credential 401.
func (suite *AbstractAuthTestSuite) TestMiddlewareStatus() {
	for _, testCase := range []struct {
		name           string
		upstreamStatus int
		expectedStatus int
	}{
		{name: "503 stays 503", upstreamStatus: http.StatusServiceUnavailable, expectedStatus: http.StatusServiceUnavailable},
		{name: "401 stays 401", upstreamStatus: http.StatusUnauthorized, expectedStatus: http.StatusUnauthorized},
		{name: "200 reaches the handler", upstreamStatus: http.StatusOK, expectedStatus: http.StatusNoContent},
	} {
		suite.Run(testCase.name, func() {
			upstream := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
				responseWriter.WriteHeader(testCase.upstreamStatus)
			}))
			defer upstream.Close()

			authConfig := authpkg.NewConfig(authpkg.KindIguazioV4)
			authConfig.Iguazio.VerificationURL = upstream.URL
			authConfig.Iguazio.VerificationMethod = http.MethodGet
			authConfig.Iguazio.RetryTimeout = 0
			authInstance := NewAbstractAuth(suite.logger, authConfig, &stubAuthenticator{verificationURL: upstream.URL})

			handler := authInstance.Middleware(nil)(http.HandlerFunc(func(responseWriter http.ResponseWriter, _ *http.Request) {
				responseWriter.WriteHeader(http.StatusNoContent)
			}))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

			suite.Require().Equal(testCase.expectedStatus, recorder.Code)
		})
	}
}

// stubAuthenticator accepts a 200, rejects a 401 and reports a 503 as a ServiceUnavailableError.
type stubAuthenticator struct {
	verificationURL string
}

func (s *stubAuthenticator) GetAuthParameters(request *http.Request, _ *authpkg.Options) (*AuthParameters, error) {
	return NewAuthParameters(request.Context(), "Bearer test-token", "", s.verificationURL, false), nil
}

func (s *stubAuthenticator) ValidateResponse(response *http.Response) error {
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return errors.New("Invalid credentials")
	case http.StatusServiceUnavailable:
		return ServiceUnavailableErrorFromResponse(response)
	}
	return nil
}

func (s *stubAuthenticator) BuildSessionFromResponse(*http.Response, *AuthParameters) (authpkg.Session, error) {
	return &AbstractSession{Username: "alice"}, nil
}

func (s *stubAuthenticator) VerifySessionType(session interface{}) (authpkg.Session, bool) {
	typedSession, ok := session.(*AbstractSession)
	return typedSession, ok
}

func TestAbstractAuthTestSuite(t *testing.T) {
	suite.Run(t, new(AbstractAuthTestSuite))
}
