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

package headers

import "strings"

// Nuclio Headers
const (
	HeaderPrefix = "X-Nuclio"

	// Function headers
	FunctionName                        = "X-Nuclio-Function-Name"
	FunctionNamespace                   = "X-Nuclio-Function-Namespace"
	WaitFunctionAction                  = "X-Nuclio-Wait-Function-Action"
	DeleteFunctionIgnoreStateValidation = "X-Nuclio-Delete-Function-Ignore-State-Validation"
	DeleteFunctionWithAPIGateways       = "X-Nuclio-Delete-Function-With-API-Gateways"
	CreationStateUpdatedTimeout         = "X-Nuclio-Creation-State-Updated-Timeout"
	FunctionEnrichApiGateways           = "X-Nuclio-Function-Enrich-Apigateways"
	ImportedFunctionOnly                = "X-Nuclio-Imported-Function-Only"
	SkipSpecCleanup                     = "X-Nuclio-Skip-Spec-Cleanup"
	VerifyExternalRegistry              = "X-Nuclio-Verify-External-Registry"
	AutofixFunctionConfiguration        = "X-Nuclio-Autofix-Function-Configuration"
	IssuerName                          = "X-Nuclio-Issuer-Name"
	Counter                             = "X-Nuclio-Counter"

	// TargetFunctionName identifies the function an auth-proxy (authOnly mode) request targets,
	// so a single DLX-side sidecar can resolve the right function's authentication config.
	TargetFunctionName = "X-Nuclio-Target-Function-Name"

	// Project headers
	ProjectName           = "X-Nuclio-Project-Name"
	ProjectNamespace      = "X-Nuclio-Project-Namespace"
	DeleteProjectStrategy = "X-Nuclio-Delete-Project-Strategy"
	ProjectsRole          = "X-Projects-Role"

	// MLRunForceSync, when set to "true" on a leader-origin project CRUD request,
	// instructs the external client to skip 2PC leader evaluation (sync-status / op_id
	// validation, current-op-id CAS) and apply the write directly. It is a break-glass
	// override for MLRun-driven recovery / migration flows where the leader has already
	// decided to mutate the CRD and does not want Nuclio to re-validate. The header is
	// ignored on non-leader requests — it must not become a way for arbitrary callers to
	// bypass leader forwarding. The wire name is kept as x-mlrun-force-sync for the
	// backwards-compatible contract; internally the option is named SkipLeaderEvaluation
	// because that describes what actually happens.
	MLRunForceSync = "x-mlrun-force-sync"

	// Invocation headers
	TargetName          = "X-Nuclio-Target"
	InvokeURL           = "X-Nuclio-Invoke-Url"
	InvokeTimeout       = "X-Nuclio-Invoke-Timeout"
	InvokeVia           = "X-Nuclio-Invoke-Via"
	InvokeTrigger       = "X-Nuclio-Invoke-Trigger"
	SkipTLSVerification = "X-Nuclio-Skip-Tls-Verification"
	Path                = "X-Nuclio-Path"
	LogLevel            = "X-Nuclio-Log-Level"
	SanitizeResponse    = "X-Nuclio-Sanitize-Response"

	// ApiGateway headers
	ApiGatewayName                      = "X-Nuclio-Api-Gateway-Name"
	ApiGatewayNamespace                 = "X-Nuclio-Api-Gateway-Namespace"
	ApiGatewayValidateFunctionExistence = "X-Nuclio-Agw-Validate-Functions-Existence"

	// Function event headers
	FunctionEventName      = "X-Nuclio-Function-Event-Name"
	FunctionEventNamespace = "X-Nuclio-Function-Event-Namespace"

	// Auth headers
	RemoteUser               = "X-Remote-User"
	V3IOSessionKey           = "X-V3io-Session-Key"
	UserID                   = "X-User-Id"
	UserGroupIds             = "X-User-Group-Ids"
	AuthorizationHeader      = "authorization"
	CookieHeader             = "Cookie"
	IguazioAuthenticatorKind = "X-IGZ-Authenticator-Kind"
	ForwardHost              = "X-Forwarded-Host"
	NuclioAuthIssuer         = "X-Nuclio-Auth-Issuer"
	NuclioAuthIdentity       = "X-Nuclio-Auth-Identity"

	// Others
	Logs           = "X-Nuclio-Logs"
	FilterContains = "X-Nuclio-Filter-Contains"
	StreamNoAck    = "X-Nuclio-Stream-No-Ack"
	Arguments      = "X-Nuclio-Arguments"

	// StreamEventDiscarded is set by the runtime wrapper on the response of an event it
	// discarded (never handed to the handler) because the worker was draining during a
	// function restart or stream rebalance. Stream triggers (kafka, v3iostream) treat it
	// as a no-ack so the event's offset is not committed and it is redelivered once the
	// worker is back, preserving at-least-once delivery. It is an internal signal
	// set by the wrapper, never by user handler code, which is why it is kept separate from
	// the user-facing StreamNoAck header.
	StreamEventDiscarded = "X-Nuclio-Stream-Event-Discarded"

	// streaming file via HTTP trigger
	FileStreamDeleteAfterSend = "X-nuclio-filestream-delete-after-send"
	FileStreamPath            = "X-nuclio-filestream-path"

	// Iguazio context headers
	IguazioContext       = "x-igz-ctx"
	IguazioContextLegacy = "igz-ctx"

	// RetryAfter tells the caller how long to wait before retrying, sent with a 503
	RetryAfter = "Retry-After"
)

func IsNuclioHeader(headerName string) bool {
	return strings.HasPrefix(headerName, HeaderPrefix)
}

// GetAllowedResponseHeaderNames returns a slice of X-Nuclio header names that are
// allowed to pass through in function invocation responses. This is useful for
// CORS ExposedHeaders configuration.
func GetAllowedResponseHeaderNames() []string {
	return []string{
		Logs, // Function logs can be returned to client
	}
}

// GetAllowedResponseHeaders returns a map of X-Nuclio headers that are allowed
// to pass through in function invocation responses. This ensures consistency
// between response filtering and CORS exposed headers configuration.
func GetAllowedResponseHeaders() map[string]bool {
	allowedHeaderNames := GetAllowedResponseHeaderNames()
	allowedHeaders := make(map[string]bool, len(allowedHeaderNames))
	for _, headerName := range allowedHeaderNames {
		allowedHeaders[headerName] = true
	}
	return allowedHeaders
}
