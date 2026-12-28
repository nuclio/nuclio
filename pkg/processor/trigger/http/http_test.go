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

package http

import (
	"context"
	"net"
	nethttp "net/http"
	"strings"
	"testing"

	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/common/status"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/processor/runtime"
	"github.com/nuclio/nuclio/pkg/processor/trigger"
	"github.com/nuclio/nuclio/pkg/processor/trigger/http/cors"

	"github.com/nuclio/logger"
	nucliozap "github.com/nuclio/zap"
	"github.com/stretchr/testify/suite"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

type TestSuite struct {
	suite.Suite
	trigger                    http
	logger                     logger.Logger
	fastDummyHTTPServer        *fasthttputil.InmemoryListener
	fastDummyHTTPServerStarted bool
}

func (suite *TestSuite) SetupSuite() {
	suite.logger, _ = nucliozap.NewNuclioZapTest("test")
	suite.trigger = http{
		AbstractTrigger: trigger.AbstractTrigger{
			Logger:     suite.logger,
			Statistics: &trigger.Statistics{},
		},
		configuration: &Configuration{},
		status:        status.NewSafeStatus(status.Ready),
	}
	suite.fastDummyHTTPServer = fasthttputil.NewInmemoryListener()
	suite.serveDummyHTTPServer(suite.trigger.onRequestFromFastHTTP())
}

func (suite *TestSuite) TearDownSuite() {
	suite.stopDummyHTTPServer()
}

func (suite *TestSuite) TestCORS() {
	client := suite.getClient()
	for _, testCase := range []struct {
		CORSAllowOrigins                  []string
		RequestOrigin                     string
		RequestMethod                     string
		RequestHeaders                    []string
		ExpectedResponseStatusCode        int
		ExpectedResponseHeaders           map[string]string
		ExpectedEventsHandledSuccessTotal uint64
		ExpectedEventsHandledFailureTotal uint64
	}{

		// happy flow
		{
			CORSAllowOrigins: []string{"foo.bar"},
			RequestOrigin:    "foo.bar",
			RequestMethod:    "GET",
			RequestHeaders: []string{
				headers.LogLevel,
			},
			ExpectedResponseStatusCode: fasthttp.StatusOK,
			ExpectedResponseHeaders: map[string]string{
				"Access-Control-Allow-Origin":  "foo.bar",
				"Access-Control-Allow-Methods": "HEAD, GET, POST, PUT, DELETE, OPTIONS, PATCH",
				"Access-Control-Max-Age":       "5",
				"Access-Control-Allow-Headers": "Accept, Content-Length, Content-Type, Authorization, X-Nuclio-Log-Level",
			},
			ExpectedEventsHandledSuccessTotal: 1,
			ExpectedEventsHandledFailureTotal: 0,
		},

		// invalid origin
		{
			CORSAllowOrigins:                  []string{"foo.bar"},
			RequestOrigin:                     "baz.bar",
			RequestMethod:                     "GET",
			ExpectedResponseStatusCode:        fasthttp.StatusBadRequest,
			ExpectedEventsHandledSuccessTotal: 0,
			ExpectedEventsHandledFailureTotal: 1,
		},

		// invalid request header
		{
			RequestOrigin: "foo.bar",
			RequestMethod: "GET",
			RequestHeaders: []string{
				"Not-supported-header",
			},
			ExpectedResponseStatusCode:        fasthttp.StatusBadRequest,
			ExpectedEventsHandledSuccessTotal: 0,
			ExpectedEventsHandledFailureTotal: 1,
		},

		// invalid request method
		{
			RequestOrigin:                     "foo.bar",
			RequestMethod:                     "ABC",
			ExpectedResponseStatusCode:        fasthttp.StatusBadRequest,
			ExpectedEventsHandledSuccessTotal: 0,
			ExpectedEventsHandledFailureTotal: 1,
		},
	} {
		suite.logger.DebugWith("Testing CORS", "testCase", testCase)

		// set cors configuration
		corsInstance := cors.NewCORS()
		if len(testCase.CORSAllowOrigins) > 0 {
			corsInstance.AllowOrigins = testCase.CORSAllowOrigins
		}
		suite.trigger.configuration.CORS = corsInstance

		// reset statistics
		suite.trigger.Statistics.EventsHandledSuccessTotal.Store(0)
		suite.trigger.Statistics.EventsHandledFailureTotal.Store(0)

		// ensure trigger is ready
		suite.trigger.status.SetStatus(status.Ready)

		// create request, use OPTIONS to trigger preflight flow
		request, err := nethttp.NewRequest(fasthttp.MethodOptions, "http://foo.bar/", nil)
		suite.Require().NoError(err, "Failed to create new request")

		// set preflight required headers
		request.Header.Set("Origin", testCase.RequestOrigin)
		request.Header.Set("Access-Control-Request-Method", testCase.RequestMethod)
		for _, headerName := range testCase.RequestHeaders {
			request.Header.Add("Access-Control-Request-Headers", headerName)
		}

		// do request
		response, err := client.Do(request)
		suite.Require().NoError(err, "Failed to do request")
		suite.logger.DebugWith("Received response",
			"headers", response.Header,
			"statusCode", response.StatusCode)

		// check for response status code
		suite.Equal(testCase.ExpectedResponseStatusCode, response.StatusCode)

		// check for response headers
		for headerName, headerValue := range testCase.ExpectedResponseHeaders {
			suite.Equal(response.Header.Get(headerName), headerValue)
		}

		// check statistic were update correspondingly
		suite.Equal(testCase.ExpectedEventsHandledSuccessTotal,
			suite.trigger.Statistics.EventsHandledSuccessTotal.Load())

		// check statistic were update correspondingly
		suite.Equal(testCase.ExpectedEventsHandledFailureTotal,
			suite.trigger.Statistics.EventsHandledFailureTotal.Load())

	}
}

func (suite *TestSuite) TestGetFieldsRepeatedQueryParameters() {
	// Repeated query params should be exposed as []string; single-value as string
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.Request.SetRequestURI("http://localhost/test?tags=new&tags=featured&tags=sale&limit=10")
	event := &Event{ctx: requestCtx}
	fields := event.GetFields()

	suite.Require().Len(fields, 2)

	tags, ok := fields["tags"].([]string)
	suite.Require().True(ok, "tags should be []string")
	suite.Require().Equal([]string{"new", "featured", "sale"}, tags)

	limit, ok := fields["limit"].(string)
	suite.Require().True(ok, "limit should be string")
	suite.Require().Equal("10", limit)

	// Single-value param must remain string
	singleCtx := &fasthttp.RequestCtx{}
	singleCtx.Request.SetRequestURI("http://localhost/?limit=10")
	singleEvent := &Event{ctx: singleCtx}
	singleFields := singleEvent.GetFields()
	suite.Require().Len(singleFields, 1)
	suite.Require().Equal("10", singleFields["limit"])
}

func (suite *TestSuite) TestGetAuthInfo() {
	// identity headers set by the auth-proxy are exposed
	requestCtx := &fasthttp.RequestCtx{}
	requestCtx.Request.Header.Set(headers.NuclioAuthIssuer, "issuer-a")
	requestCtx.Request.Header.Set(headers.NuclioAuthIdentity, "alice")
	authInfo := (&Event{ctx: requestCtx}).GetAuthInfo()
	suite.Require().NotNil(authInfo)
	suite.Require().Equal("issuer-a", authInfo.Issuer)
	suite.Require().Equal("alice", authInfo.Identity)

	// a single non-empty header is enough
	requestCtx = &fasthttp.RequestCtx{}
	requestCtx.Request.Header.Set(headers.NuclioAuthIdentity, "alice")
	authInfo = (&Event{ctx: requestCtx}).GetAuthInfo()
	suite.Require().NotNil(authInfo)
	suite.Require().Equal("", authInfo.Issuer)
	suite.Require().Equal("alice", authInfo.Identity)

	// no identity headers: no auth info
	suite.Require().Nil((&Event{ctx: &fasthttp.RequestCtx{}}).GetAuthInfo())
}

func (suite *TestSuite) TestInternalHealthiness() {
	client := suite.getClient()
	for _, testCase := range []struct {
		name string
	}{
		{
			name: "sanity",
		},
	} {

		suite.Run(testCase.name, func() {
			suite.logger.DebugWith("Testing internal healthiness endpoint", "testCase", testCase)

			// ensure trigger is ready
			suite.trigger.status.SetStatus(status.Ready)

			request, err := nethttp.NewRequest(nethttp.MethodGet,
				"http://foo.bar"+string(suite.trigger.internalHealthPath),
				nil)
			suite.Require().NoError(err, "Failed to create new request")

			// do request
			response, err := client.Do(request)
			suite.Require().NoError(err, "Failed to do request")
			suite.logger.DebugWith("Received response",
				"headers", response.Header,
				"statusCode", response.StatusCode)

			suite.Require().Equal(response.StatusCode, nethttp.StatusOK)
		})

	}
}

func (suite *TestSuite) TestHttpTriggerMode() {
	for _, testCase := range []struct {
		name         string
		config       string
		expectedMode TriggerMode
	}{
		{name: "async-mode",
			config: `
metadata:
  name: python handler
spec:
  triggers:
    http:
      attributes:
        mode: async
`,
			expectedMode: TriggerModeAsync},
		{name: "mode-not-defined",
			config: `
metadata:
  name: python handler
spec:
  triggers:
    http:
`,
			expectedMode: TriggerModeSync,
		},
		{name: "sync-mode",
			config: `
metadata:
  name: python handler
spec:
  triggers:
    http:
      attributes:
        mode: sync
`,
			expectedMode: TriggerModeSync,
		},
	} {
		suite.Run(testCase.name, func() {
			config := functionconfig.Config{}
			reader, err := functionconfig.NewReader(suite.logger)
			suite.Require().NoError(err, "Can't create reader")

			err = reader.Read(strings.NewReader(testCase.config), "processor", &config)
			suite.Require().NoError(err, "Can't reader configuration")

			httpTrigger := config.Spec.Triggers["http"]
			httpConfig, err := NewConfiguration("id", &httpTrigger, &runtime.Configuration{})
			suite.Require().NoError(err)
			suite.Require().Equal(httpConfig.Mode, testCase.expectedMode)
		})
	}
}

func (suite *TestSuite) serveDummyHTTPServer(handler fasthttp.RequestHandler) {
	go func() {
		suite.fastDummyHTTPServerStarted = true
		if err := fasthttp.Serve(suite.fastDummyHTTPServer, handler); err != nil {
			suite.Require().NoError(err, "Failed to serve")
		}
	}()
}

func (suite *TestSuite) stopDummyHTTPServer() {
	if suite.fastDummyHTTPServerStarted {
		suite.fastDummyHTTPServer.Close() // nolint: errcheck
	}
	suite.fastDummyHTTPServerStarted = false
}

func (suite *TestSuite) getClient() *nethttp.Client {
	return &nethttp.Client{
		Transport: &nethttp.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return suite.fastDummyHTTPServer.Dial()
			},
		},
	}
}

func TestHTTPSuite(t *testing.T) {
	suite.Run(t, new(TestSuite))
}
