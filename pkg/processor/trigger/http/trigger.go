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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	nethttp "net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/common/status"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/processor/eventprocessor"
	"github.com/nuclio/nuclio/pkg/processor/runtime"
	"github.com/nuclio/nuclio/pkg/processor/trigger"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/zap"
	"github.com/valyala/fasthttp"
)

var (
	timeoutResponse = []byte(`{"error": "handler timed out"}`)
)

type http struct {
	trigger.AbstractTrigger
	configuration      *Configuration
	events             []Event
	bufferLoggerPool   *nucliozap.BufferLoggerPool
	status             *status.SafeStatus
	server             *fasthttp.Server
	internalHealthPath []byte

	eventTimeout time.Duration

	// externalAuth is true when the trigger's authentication mode is external
	externalAuth bool
}

func newTrigger(logger logger.Logger,
	workerAllocator eventprocessor.Allocator,
	configuration *Configuration,
	restartTriggerChan chan trigger.Trigger) (trigger.Trigger, error) {

	bufferLoggerPool, err := nucliozap.NewBufferLoggerPool(8,
		configuration.ID,
		"json",
		nucliozap.DebugLevel)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create buffer loggers")
	}

	numWorkers := len(workerAllocator.GetObjects())

	abstractTrigger, err := trigger.NewAbstractTrigger(logger,
		workerAllocator,
		&configuration.Configuration,
		"sync",
		"http",
		configuration.Name,
		restartTriggerChan)
	if err != nil {
		return nil, errors.New("Failed to create abstract trigger")
	}

	newTrigger := http{
		AbstractTrigger:    abstractTrigger,
		configuration:      configuration,
		bufferLoggerPool:   bufferLoggerPool,
		status:             status.NewSafeStatus(status.Initializing),
		internalHealthPath: []byte(InternalHealthPath),
	}

	authenticationMode, _ := configuration.Attributes[auth.AttributeAuthenticationMode].(string)
	newTrigger.externalAuth = auth.AuthenticationMode(authenticationMode) == auth.AuthenticationModeExternal

	newTrigger.Trigger = &newTrigger
	newTrigger.allocateEvents(numWorkers)

	if newTrigger.eventTimeout, err = newTrigger.configuration.RuntimeConfiguration.Spec.GetEventTimeout(); err != nil {
		return nil, errors.Wrap(err, "Failed to get event timeout")
	}

	if functionconfig.BatchModeEnabled(configuration.Batch) {
		if batchTimeout, err := time.ParseDuration(configuration.Batch.Timeout); err != nil {
			return nil, errors.Errorf("Could not parse batch timeout: %s", configuration.Batch.Timeout)
		} else {
			workerAvailabilityTimeout := time.Duration(*newTrigger.configuration.WorkerAvailabilityTimeoutMilliseconds) * time.Millisecond
			go newTrigger.StartBatcher(batchTimeout, workerAvailabilityTimeout)
		}
		newTrigger.Logger.Debug("Batcher started")
	}
	return &newTrigger, nil
}

func (h *http) Start(checkpoint functionconfig.Checkpoint) error {
	h.Logger.InfoWith("Starting",
		"listenAddress", h.configuration.URL,
		"readBufferSize", h.configuration.ReadBufferSize,
		"maxRequestBodySize", h.configuration.MaxRequestBodySize,
		"reduceMemoryUsage", h.configuration.ReduceMemoryUsage,
		"cors", h.configuration.CORS)

	h.server = &fasthttp.Server{
		Handler:            h.onRequestFromFastHTTP(),
		Name:               "nuclio",
		ReadBufferSize:     h.configuration.ReadBufferSize,
		Logger:             NewFastHTTPLogger(h.Logger),
		MaxRequestBodySize: h.configuration.MaxRequestBodySize,
		ReduceMemoryUsage:  h.configuration.ReduceMemoryUsage,
	}

	// start listening
	go h.server.ListenAndServe(h.configuration.URL) // nolint: errcheck

	h.status.SetStatus(status.Ready)
	return nil
}

func (h *http) Stop(force bool) (functionconfig.Checkpoint, error) {
	h.Logger.Debug("Stopping HTTP trigger")

	h.status.SetStatus(status.Stopped)

	if h.server != nil {
		err := h.server.Shutdown()

		if err != nil {
			return nil, errors.Wrap(err, "Failed to stop server")
		}
	}

	return nil, nil
}

func (h *http) SignalWorkersToTerminate() error {
	h.status.SetStatus(status.Stopping)
	return h.AbstractTrigger.SignalWorkersToTerminate()
}

func (h *http) GetConfig() map[string]interface{} {
	return common.StructureToMap(h.configuration)
}

func (h *http) PrepareEventAndSubmitToBatch(ctx *fasthttp.RequestCtx) (chan interface{}, context.CancelFunc) {
	event := &Event{
		ctx:          ctx,
		externalAuth: h.externalAuth,
	}
	return h.SubmitEventToBatch(event)
}

func (h *http) AllocateWorkerAndSubmitEvent(ctx *fasthttp.RequestCtx,
	functionLogger logger.Logger,
	timeout time.Duration) (response nuclio.ProcessingResult, workerInstance eventprocessor.EventProcessor, submitError error, processError error) {

	defer h.HandleSubmitPanic(workerInstance, &submitError)

	// allocate a worker
	workerInstance, _, err := h.allocateWorker(timeout)
	if err != nil {
		return nil, workerInstance, err, nil
	}

	// submit to worker
	response, processError = h.SubmitEventToWorker(functionLogger, workerInstance, &Event{ctx: ctx, externalAuth: h.externalAuth})
	return response, workerInstance, nil, processError
}

func (h *http) flushIfTimeout(ctx *fasthttp.RequestCtx, processError error) bool {
	if processError != nil {
		if typedError, ok := processError.(nuclio.WithStatusCode); ok {
			if typedError.StatusCode() == nethttp.StatusRequestTimeout {
				// time out context
				ctx.SetStatusCode(nethttp.StatusRequestTimeout)
				bodyWrite := func(w *bufio.Writer) {
					w.Write(timeoutResponse) // nolint: errcheck
					w.Flush()                // nolint: errcheck
				}

				// This doesn't flush automatically, you still need to give fasthttp some
				// time to process
				ctx.SetBodyStreamWriter(bodyWrite)
				return true
			}
		}
	}
	return false
}

func (h *http) allocateWorker(timeout time.Duration) (eventprocessor.EventProcessor, int, error) {
	// allocate a worker
	workerInstance, err := h.WorkerAllocator.Allocate(timeout)
	if err != nil {
		h.UpdateStatistics(false, 1)
		return nil, -1, errors.Wrap(err, "Failed to allocate worker")
	}

	// use the event @ the worker index
	// TODO: event already used?
	workerIndex := workerInstance.GetIndex()
	if workerIndex < 0 || workerIndex >= len(h.events) {
		h.WorkerAllocator.Release(workerInstance)
		return nil, -1, errors.Errorf("Worker index (%d) bigger than size of event pool (%d)", workerIndex, len(h.events))
	}
	return workerInstance, workerIndex, nil
}

func (h *http) onRequestFromFastHTTP() fasthttp.RequestHandler {

	// when CORS is enabled, processor HTTP server is responding to "PreflightRequestMethod" (e.g.: OPTIONS)
	// That means => function will not be able to answer on the method configured by PreflightRequestMethod
	return func(ctx *fasthttp.RequestCtx) {

		// ensure request is part of CORS pre-flight
		if h.ensureRequestIsCORSPreflightRequest(ctx) {
			h.handlePreflightRequest(ctx)
		} else {
			h.handleRequest(ctx)
		}
	}
}

func (h *http) ensureRequestIsCORSPreflightRequest(ctx *fasthttp.RequestCtx) bool {
	if !h.configuration.corsEnabled() {

		// no cors is enabled, irrelevant
		return false
	}

	requestMethod := common.ByteSliceToString(ctx.Method())
	if requestMethod != h.configuration.CORS.PreflightRequestMethod {

		// request method is not preflight method
		return false
	}

	// access control request method must not be empty
	// access control describe the actual request method to be made (on the post pre-preflight request)
	accessControlRequestMethod := common.ByteSliceToString(ctx.Request.Header.Peek("Access-Control-Request-Method"))
	return len(accessControlRequestMethod) != 0
}

func (h *http) preflightRequestValidation(ctx *fasthttp.RequestCtx) bool {
	requestHeaders := &ctx.Request.Header
	accessControlRequestMethod := common.ByteSliceToString(requestHeaders.Peek("Access-Control-Request-Method"))
	accessControlRequestHeaders := common.ByteSliceToString(requestHeaders.Peek("Access-Control-Request-Headers"))

	// ensure origin is allowed
	origin := common.ByteSliceToString(requestHeaders.Peek("Origin"))
	corsConfiguration := h.configuration.CORS
	if !corsConfiguration.OriginAllowed(origin) {
		h.Logger.DebugWith("Origin is not allowed",
			"allowOrigins", h.configuration.CORS.AllowOrigins)
		return false
	}

	// request is outside the scope of CORS specifications
	if !corsConfiguration.MethodAllowed(accessControlRequestMethod) {
		h.Logger.DebugWith("Request method is not allowed",
			"allowMethods", h.configuration.CORS.AllowMethods)
		return false
	}

	// ensure request headers allowed, it is possible (and valid) to be empty
	if accessControlRequestHeaders != "" {
		if !corsConfiguration.HeadersAllowed(strings.Split(accessControlRequestHeaders, ", ")) {
			h.Logger.DebugWith("Request headers are not allowed",
				"accessControlRequestHeaders", accessControlRequestHeaders,
				"allowHeaders", h.configuration.CORS.AllowHeaders)
			return false
		}
	}
	return true
}

func (h *http) handlePreflightRequest(ctx *fasthttp.RequestCtx) {
	responseHeaders := &ctx.Response.Header
	corsConfiguration := h.configuration.CORS

	// default to bad preflight request unless all specifications are valid
	ctx.SetStatusCode(nethttp.StatusBadRequest)

	// always return vary <- https://stackoverflow.com/a/25329887
	responseHeaders.Add("Vary", "Origin")
	responseHeaders.Add("Vary", "Access-Control-Request-Method")
	responseHeaders.Add("Vary", "Access-Control-Request-Headers")

	// ensure preflight request headers are valid
	if !h.preflightRequestValidation(ctx) {
		h.UpdateStatistics(false, 1)
		return
	}

	// indicate whether resource can be shared
	origin := common.ByteSliceToString(ctx.Request.Header.Peek("Origin"))
	responseHeaders.Set("Access-Control-Allow-Origin", origin)

	// indicate resource support credentials
	if corsConfiguration.AllowCredentials {
		responseHeaders.Set("Access-Control-Allow-Credentials", corsConfiguration.EncodeAllowCredentialsHeader())
	}

	// set preflight results max age
	responseHeaders.Set("Access-Control-Max-Age", corsConfiguration.EncodePreflightMaxAgeSeconds())

	// indicate what methods can be used
	responseHeaders.Set("Access-Control-Allow-Methods", corsConfiguration.EncodedAllowMethods())

	// indicate what headers can be used
	responseHeaders.Set("Access-Control-Allow-Headers", corsConfiguration.EncodeAllowHeaders())

	// specifications met, set preflight request as OK
	ctx.SetStatusCode(nethttp.StatusOK)
	h.UpdateStatistics(true, 1)
}

func (h *http) preHandleRequestValidation(ctx *fasthttp.RequestCtx) bool {
	// Here, we want to allow not only the 'ready' status but also the 'stopping' status,
	// as it indicates that the HTTP service is about to stop. This allows it to process
	// requests during this time while also informing the readiness probe that the service
	// is no longer ready, preventing Kubernetes from sending further traffic to the pod.
	if ok := h.preHandleStatusValidation(ctx,
		status.Ready,
		status.Stopping); !ok {
		return false
	}
	// if cors is enabled, ensure request is valid
	if h.configuration.corsEnabled() {

		// always return vary <- https://stackoverflow.com/a/25329887
		ctx.Response.Header.Add("Vary", "Origin")

		// ensure origin is allowed
		origin := common.ByteSliceToString(ctx.Request.Header.Peek("Origin"))
		if !h.configuration.CORS.OriginAllowed(origin) {
			h.Logger.DebugWith("Origin is not allowed",
				"allowOrigins", h.configuration.CORS.AllowOrigins)
			return false
		}

		// indicate whether resource can be shared
		ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)

		// indicate resource support credentials
		if h.configuration.CORS.AllowCredentials {
			ctx.Response.Header.Set("Access-Control-Allow-Credentials",
				h.configuration.CORS.EncodeAllowCredentialsHeader())
		}

		// set expose headers
		if len(h.configuration.CORS.ExposeHeaders) > 0 {
			ctx.Response.Header.Set("Access-Control-Expose-Headers",
				h.configuration.CORS.EncodeExposeHeaders())
		}
	}
	return true
}

func (h *http) preHandleStatusValidation(ctx *fasthttp.RequestCtx, expectedStatuses ...status.Status) bool {
	// Ensure the server is running
	if triggerStatus := h.status.GetStatus(); !triggerStatus.OneOf(expectedStatuses...) {
		h.Logger.DebugWith("Pre-handle validation failed because trigger is not ready",
			"triggerName", h.Name,
			"triggerKind", h.Kind,
			"triggerStatus", triggerStatus)
		ctx.Response.SetStatusCode(nethttp.StatusServiceUnavailable)
		msg := map[string]interface{}{
			"error":  "Server not ready",
			"status": h.status.String(),
		}

		if err := json.NewEncoder(ctx).Encode(msg); err != nil {
			h.Logger.WarnWith("Can't encode error message", "error", err)
		}
		return false
	}
	return true
}

func (h *http) handleRequest(ctx *fasthttp.RequestCtx) {
	// internal endpoint to allow clients the information whether the http server is taking requests in
	// this is an internal endpoint, we do not want to update statistics here
	if bytes.HasPrefix(ctx.URI().Path(), h.internalHealthPath) {
		h.handleInternalHealthCheck(ctx)
		return
	}

	// perform pre request handling validation
	if !h.preHandleRequestValidation(ctx) {

		// in case validation failed, stop here
		h.UpdateStatistics(false, 1)
		return
	}
	// get the log level required
	responseLogLevel := ctx.Request.Header.Peek(headers.LogLevel)
	functionLogger, bufferLogger := h.resolveRequestLogger(ctx, responseLogLevel)

	// bufferLogger lifetime: returned to the pool when the handler returns, on every path
	// (success, error, timeout). Guarded against nil because resolveRequestLogger only allocates
	// when logs were requested by the caller via the LogLevel header.
	if bufferLogger != nil {
		defer h.bufferLoggerPool.Release(bufferLogger)
	}

	var timedOut bool
	var response nuclio.ProcessingResult
	var submitError error
	var processError error
	var workerInstance eventprocessor.EventProcessor

	if functionconfig.BatchModeEnabled(h.configuration.Batch) {
		response, submitError, processError, timedOut = h.processRequestInBatchNode(ctx)
	} else {
		// TODO: change to return runtime.ResponseWithErrors
		response, workerInstance, submitError, processError = h.AllocateWorkerAndSubmitEvent(ctx,
			functionLogger,
			time.Duration(*h.configuration.WorkerAvailabilityTimeoutMilliseconds)*time.Millisecond)
	}

	// Use sync.Once to ensure worker is released exactly once, regardless of code path
	var releaseOnce sync.Once
	releaseWorker := func() {
		releaseOnce.Do(func() {
			h.WorkerAllocator.Release(workerInstance)
		})
	}

	// Track if we're setting up streaming - if so, outer defer should NOT release
	// (the streaming callback will handle release after streaming completes)
	streamingMode := false

	// Safety net: ensure worker is always released when handler returns
	// But skip if we're in streaming mode (callback will release)
	defer func() {
		if !streamingMode {
			releaseWorker()
		}
	}()

	errorDuringProcessing := processError != nil || submitError != nil || timedOut
	// if any error happened or response is not a stream, then release the worker instance asap
	if errorDuringProcessing ||
		response == nil || response != nil && !response.IsStream() {
		releaseWorker()
	}

	// if we got a process error, check if we timed out
	if processError != nil {
		timedOut = h.flushIfTimeout(ctx, processError)
	}

	if timedOut {
		return
	}

	h.setLogs(ctx, bufferLogger, responseLogLevel)

	// if we failed to submit the event to a worker
	if submitError != nil {
		h.setSubmitError(ctx, submitError)
		return
	}

	if processError != nil {
		h.setProcessError(ctx, processError)
		return
	}

	fileStreamPath, fileStreamDeleteAfterSend := h.applyResponseHeaders(ctx, response)

	// should be set before body is set
	// set content type if set
	if response.GetContentType() != "" {
		ctx.SetContentType(response.GetContentType())
	}

	// set status code if set
	if response.GetStatusCode() != 0 {
		ctx.Response.SetStatusCode(response.GetStatusCode())
	}

	if fileStreamPath != "" {
		h.setResponseFromFile(ctx, fileStreamPath, fileStreamDeleteAfterSend)
	} else {
		// set body
		switch typedResponse := response.GetBody().(type) {
		case []byte:
			ctx.Response.SetBodyRaw(response.GetBody().([]byte))
		case io.ReadCloser:
			// SetBodyStreamWriter registers a callback that runs AFTER the handler returns.
			// The callback will release the worker after streaming completes.
			// Mark streaming mode so the outer defer doesn't release early.
			streamingMode = true
			flushPeriod := h.configuration.streamingFlushPeriodDuration
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				// Ensure worker is released after streaming
				defer releaseWorker()

				// Copy stream from function (typedResponse) to the response writer (w).
				// When flushPeriod <= 0 we pass w itself: data is written to the bufio.Writer and
				// we only flush at the end below. When flushPeriod > 0 we wrap w in periodicFlushWriter
				// so the buffer is flushed at most every flushPeriod during the copy, giving the client
				// incremental data instead of only when the stream ends
				var copyTarget io.Writer = w
				if flushPeriod > 0 {
					copyTarget = &periodicFlushWriter{writer: w, flushPeriod: flushPeriod}
				}
				_, copyErr := io.Copy(copyTarget, typedResponse)
				if copyErr != nil {
					h.Logger.WarnWith("Failed to copy stream to response", "error", copyErr)
					// In sync mode, mark worker for restart to clean up connection resources
					// (e.g., when client disconnected mid-stream)
					// the reason why we do it only in sync mode is that in async mode,
					// the connection will not be reused anyway
					if h.configuration.Mode == TriggerModeSync {
						workerInstance.SetStatus(status.RestartRequired)
					}
				}
				// Close explicitly because io.Copy doesn't close the source,
				// and SetBodyStreamWriter (unlike SetBodyStream) has no reference to close it
				if err := typedResponse.Close(); err != nil {
					h.Logger.WarnWith("Failed to close response stream", "error", err)
				}

				if streamingMode && copyErr == nil {
					workerInstance.StreamProcessedSuccessfully()
				}
				// Flush any remaining buffered data
				if err := w.Flush(); err != nil {
					h.Logger.WarnWith("Failed to flush response stream", "error", err)
				}
			})
		}
	}

}

func (h *http) handleInternalHealthCheck(ctx *fasthttp.RequestCtx) {
	// here we want to allow only ready status
	// because as soon as status has become non-ready,
	// we want k8s to stop sending traffic to this pod
	if ok := h.preHandleStatusValidation(
		ctx,
		status.Ready); !ok {
		return
	}
	ctx.Response.SetStatusCode(nethttp.StatusOK)
}

func (h *http) resolveRequestLogger(ctx *fasthttp.RequestCtx, responseLogLevel []byte) (logger.Logger, *nucliozap.BufferLogger) {
	var functionLogger logger.Logger
	var bufferLogger *nucliozap.BufferLogger

	// check if we need to return the logs as part of the response in the header
	if responseLogLevel != nil {

		// set the function logger to the runtime's logger capable of writing to a buffer
		bufferLogger, _ = h.bufferLoggerPool.Allocate(nil)

		// set the logger level
		bufferLogger.Logger.SetLevel(nucliozap.GetLevelByName(string(responseLogLevel)))

		// write open bracket for JSON
		bufferLogger.Buffer.Write([]byte("["))

		// set the function logger to that of the chosen buffer logger
		functionLogger, _ = nucliozap.NewMuxLogger(bufferLogger.Logger, h.Logger)
	}
	return functionLogger, bufferLogger
}

func (h *http) processRequestInBatchNode(ctx *fasthttp.RequestCtx) (
	response nuclio.ProcessingResult,
	submitError error,
	processError error,
	timedOut bool,
) {
	// cancelProcessing is a function that cancels the context to gracefully handle
	// channel closure and avoid potential deadlocks
	responseChan, cancelProcessing := h.PrepareEventAndSubmitToBatch(ctx)
	defer close(responseChan)

	// this flag indicates whether processing has been canceled
	var processingCancelled bool
	var responseFromBatch any

	// wait for either event processing to finish or for the waiting timeout to pass
	if h.eventTimeout != 0 {
		select {
		case <-time.After(h.eventTimeout):
			// timeout occurred, cancel event processing and signal the caller via timedOut.
			// response / submitError / processError stay as their zero values
			cancelProcessing()
			processingCancelled = true
			timedOut = true
		case responseFromChan := <-responseChan:
			responseFromBatch = responseFromChan
		}
	} else {
		responseFromBatch = <-responseChan
	}
	// if event processing is not yet canceled, cancel it
	if !processingCancelled {
		cancelProcessing()
	}
	// handle the response received from batch processing
	switch typedResponse := responseFromBatch.(type) {
	case *runtime.ResponseWithErrors:
		response = &typedResponse.Response
		submitError = typedResponse.SubmitError
		processError = typedResponse.ProcessError
	case nuclio.ProcessingResult:
		response = typedResponse
	}

	return response, submitError, processError, timedOut
}

func (h *http) setSubmitError(ctx *fasthttp.RequestCtx, submitError error) {
	switch errors.Cause(submitError) {

	// no available workers
	case eventprocessor.ErrNoAvailableObjectsImmediately, eventprocessor.ErrNoAvailableObjectsTimeout, eventprocessor.ErrAllObjectsAreTerminated:
		h.Logger.WarnWith("No workers available",
			"err", submitError.Error())
		ctx.Response.SetStatusCode(nethttp.StatusServiceUnavailable)

		// something else - most likely a bug
	default:
		h.Logger.WarnWith("Failed to submit event",
			"err", submitError.Error())
		ctx.Response.SetStatusCode(nethttp.StatusInternalServerError)
	}
}

func (h *http) setProcessError(ctx *fasthttp.RequestCtx, processError error) {
	var statusCode int

	// check if the user returned an error with a status code
	switch typedError := processError.(type) {
	case nuclio.WithStatusCode:
		statusCode = typedError.StatusCode()
	default:
		// if the user didn't use one of the errors with status code, return internal error
		statusCode = nethttp.StatusInternalServerError
	}

	ctx.Response.SetStatusCode(statusCode)
	ctx.Response.SetBodyString(processError.Error())
}

// applyResponseHeaders writes the response's headers onto ctx while intercepting the special
// file-stream headers. Those headers are returned to the caller so it can decide how to deliver
// the body (in-memory bytes, streaming reader, or file stream).
func (h *http) applyResponseHeaders(ctx *fasthttp.RequestCtx, response nuclio.ProcessingResult) (fileStreamPath string, fileStreamDeleteAfterSend bool) {
	for headerKey, headerValue := range response.GetHeaders() {

		// special header: signals the file-stream body should be deleted after send
		if strings.EqualFold(headerKey, headers.FileStreamDeleteAfterSend) {
			fileStreamDeleteAfterSend = true
			continue
		}

		switch typedHeaderValue := headerValue.(type) {
		case string:

			// special header: signals the body is a file-stream located at this path
			if strings.EqualFold(headerKey, headers.FileStreamPath) {
				fileStreamPath = typedHeaderValue
				continue
			}
			ctx.Response.Header.Set(headerKey, typedHeaderValue)
		case int:
			ctx.Response.Header.Set(headerKey, strconv.Itoa(typedHeaderValue))
		}
	}
	return fileStreamPath, fileStreamDeleteAfterSend
}

func (h *http) setResponseFromFile(ctx *fasthttp.RequestCtx, fileStreamPath string, fileStreamDeleteAfterSend bool) {
	response, err := newFileResponse(h.Logger, fileStreamPath, fileStreamDeleteAfterSend)
	if err != nil {
		if os.IsNotExist(err) {
			ctx.Response.SetStatusCode(nethttp.StatusNotFound)
		} else {
			h.Logger.WarnWith("Failed to open file for file streaming", "error", err)
			ctx.Response.SetStatusCode(nethttp.StatusInternalServerError)
		}

		return
	}
	// this is not a blocking call, so we can use it only for file steaming, because the file persists on FS
	// and worker is not involved in streaming
	// it also closes fileResponse when done
	ctx.Response.SetBodyStream(response, -1)
}

func (h *http) allocateEvents(size int) {
	h.events = make([]Event, size)
	for i := 0; i < size; i++ {
		h.events[i] = Event{}
	}
}

// setLogs attaches user code logs to the HTTP response header (if enabled).
// It finalizes the buffer logger output as a JSON array and sets it in the response header,
// unless the content size exceeds the header size limit (4096 bytes).
// This allows returning logs from the user code execution back to the client.
// Ownership of bufferLogger stays with the caller (handleRequest releases it via defer).
func (h *http) setLogs(ctx *fasthttp.RequestCtx, bufferLogger *nucliozap.BufferLogger, responseLogLevel []byte) {
	if responseLogLevel == nil {
		return
	}
	// remove trailing comma
	logContents := bufferLogger.Buffer.Bytes()

	// if there are no logs, we will only have the open bracket '[' we wrote before processing and we
	// want to keep that. so only remove the last character if there's more than the open bracket
	if len(logContents) > 1 {
		logContents = logContents[:len(logContents)-1]
	}

	// write close bracket for JSON
	logContents = append(logContents, byte(']'))

	// there's a limit on the amount of logs that can be passed in a header
	if len(logContents) < 4096 {
		ctx.Response.Header.SetBytesV(headers.Logs, logContents)
	} else {
		h.Logger.Warn("Skipped setting logs in header cause of size limit")
	}
}
