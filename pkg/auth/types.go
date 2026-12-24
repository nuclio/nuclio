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

package auth

import (
	stderrors "errors"
	"net/http"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/nuclio/errors"
)

// AuthenticationMode is the authentication mode for API gateways and ingress resources.
type AuthenticationMode string

const (
	AuthenticationModeNone      AuthenticationMode = "none"
	AuthenticationModeBasicAuth AuthenticationMode = "basicAuth"
	AuthenticationModeAccessKey AuthenticationMode = "accessKey"
	AuthenticationModeOauth2    AuthenticationMode = "oauth2"
	AuthenticationModeIguazio   AuthenticationMode = "iguazio"
	AuthenticationModeAPI       AuthenticationMode = "api"
	AuthenticationModeBrowser   AuthenticationMode = "browser"

	// AttributeAuthenticationMode is the key for the authentication mode in HTTP trigger attributes.
	AttributeAuthenticationMode = "authenticationMode"

	// AttributeAuthentication and AttributeBasicAuth are the keys of the mode-specific authentication
	// config nested inside the HTTP trigger attributes.
	AttributeAuthentication = "authentication"
	AttributeBasicAuth      = "basicAuth"
)

type Kind string

const (
	KindNop       = "nop"
	KindIguazio   = "iguazio"
	KindIguazioV4 = "iguazio-v4"
)

// ProxyMode selects how the auth-proxy operates.
type ProxyMode string

const (
	// ProxyModeReverseProxy fronts a function: authenticates each request, forwards allowed ones to the processor.
	ProxyModeReverseProxy ProxyMode = "reverseProxy"

	// ProxyModeAuthOnly serves only the /auth endpoint (called by the DLX); does no forwarding.
	ProxyModeAuthOnly ProxyMode = "authOnly"

	// defaultRetryAfter is the wait between 503 retries when the response carries no usable Retry-After.
	defaultRetryAfter = time.Second

	// maxRetryAfter caps a single wait so a large Retry-After cannot stall the request.
	maxRetryAfter = 5 * time.Second
)

type SessionContextKey string

const (
	IguazioContextKey     SessionContextKey = "IguazioSession"
	NopContextKey         SessionContextKey = "NopSession"
	AuthSessionContextKey SessionContextKey = "AuthSession"
)

func ContextKeyByKind(kind Kind) SessionContextKey {
	switch kind {
	case KindNop:
		return NopContextKey
	case KindIguazio, KindIguazioV4:
		return IguazioContextKey
	default:
		return NopContextKey
	}
}

// Function level authentication configuration, resolved from the HTTP trigger's attributes.

// FunctionAuthConfig is the authentication configuration resolved for a single function.
type FunctionAuthConfig struct {
	Mode              AuthenticationMode
	BasicAuthUsername string
	BasicAuthPassword string // plaintext input; cleared after hashing in reverseProxy mode

	// BasicAuthPasswordHash is the bcrypt hash of BasicAuthPassword. Set by NewReverseProxyAuthenticator
	// so the plaintext is never held in memory for the pod's lifetime.
	BasicAuthPasswordHash []byte
}

// Validate checks mode-specific required fields.
func (c FunctionAuthConfig) Validate() error {
	if c.Mode == AuthenticationModeBasicAuth {
		if c.BasicAuthUsername == "" {
			return errors.New("Basic-auth username must be provided")
		}
		if c.BasicAuthPassword == "" {
			return errors.New("Basic-auth password must be provided")
		}
	}
	return nil
}

// httpTriggerAuthAttrs is the decode target for the HTTP trigger's auth-related attributes.
type httpTriggerAuthAttrs struct {
	AuthenticationMode string `mapstructure:"authenticationMode"`
	Authentication     *struct {
		BasicAuth *struct {
			Username string `mapstructure:"username"`
			Password string `mapstructure:"password"`
		} `mapstructure:"basicAuth"`
	} `mapstructure:"authentication"`
}

// FunctionAuthConfigFromAttributes decodes authenticationMode + authentication.basicAuth from an HTTP
// trigger's free-form attributes.
func FunctionAuthConfigFromAttributes(attributes map[string]interface{}, defaultMode AuthenticationMode) (FunctionAuthConfig, error) {
	var decoded httpTriggerAuthAttrs
	if err := mapstructure.Decode(attributes, &decoded); err != nil {
		return FunctionAuthConfig{}, errors.Wrap(err, "Failed to decode HTTP trigger attributes")
	}

	mode := AuthenticationMode(decoded.AuthenticationMode)
	if mode == "" {
		mode = defaultMode
	}

	authConfig := FunctionAuthConfig{Mode: mode}
	switch mode {
	case AuthenticationModeNone, AuthenticationModeAPI, AuthenticationModeBrowser:
		// known modes that don't require any additional config
	case AuthenticationModeBasicAuth:
		if decoded.Authentication != nil && decoded.Authentication.BasicAuth != nil {
			authConfig.BasicAuthUsername = decoded.Authentication.BasicAuth.Username
			authConfig.BasicAuthPassword = decoded.Authentication.BasicAuth.Password
		}
	default:
		return FunctionAuthConfig{}, errors.Errorf("Unknown authentication mode: %s", decoded.AuthenticationMode)
	}

	if err := authConfig.Validate(); err != nil {
		return FunctionAuthConfig{}, err
	}
	return authConfig, nil
}

// FunctionLevelAuthenticationModes are the authentication modes valid for an HTTP trigger's
// authenticationMode attribute: mode-based API authentication, browser-redirect authentication, and
// static basic-auth credentials. AuthenticationModeNone (no additional authentication) is deliberately
// excluded - it means the function-level auth-proxy gate itself does not apply.
var FunctionLevelAuthenticationModes = map[AuthenticationMode]struct{}{
	AuthenticationModeAPI:       {},
	AuthenticationModeBrowser:   {},
	AuthenticationModeBasicAuth: {},
}

// IsFunctionLevelAuthenticationMode reports whether mode is one of FunctionLevelAuthenticationModes.
func IsFunctionLevelAuthenticationMode(mode string) bool {
	_, ok := FunctionLevelAuthenticationModes[AuthenticationMode(mode)]
	return ok
}

// DefaultIguazioRetryTimeout is how long a verification call answered with 503 keeps being retried by default.
const DefaultIguazioRetryTimeout = 10 * time.Second

type IguazioConfig struct {
	Timeout                time.Duration
	VerificationURL        string
	VerificationMethod     string
	CacheSize              int
	CacheExpirationTimeout time.Duration
	SkipTLSVerification    bool

	// igz < v4
	VerificationDataEnrichmentURL string

	// RetryTimeout bounds how long a verification call answered with 503 is retried, counted from the first 503;
	// zero disables retrying.
	RetryTimeout time.Duration
}

type Config struct {
	Kind    Kind
	Iguazio *IguazioConfig
}

func NewConfig(kind Kind) *Config {
	config := &Config{
		Kind: kind,
	}
	skipTLSVerification := false
	if kind == KindIguazio || kind == KindIguazioV4 {
		skipTLSVerification = true
		config.Iguazio = &IguazioConfig{
			CacheSize:              100,
			Timeout:                30 * time.Second,
			CacheExpirationTimeout: 30 * time.Second,
			RetryTimeout:           DefaultIguazioRetryTimeout,
			SkipTLSVerification:    skipTLSVerification,
		}
	}
	return config
}

type Options struct {
	EnrichDataPlane bool
}

type Session interface {
	GetUsername() string
	GetPassword() string
	GetUserID() string
	GetGroupIDs() []string
	CompileAuthorizationHeader() string
	GetUserLabels() map[string]string
}

type Auth interface {
	Authenticate(request *http.Request, options *Options) (Session, error)
	Middleware(options *Options) func(http.Handler) http.Handler
	Kind() Kind
}

// ServiceUnavailableError is returned when the identity service sheds load (503) instead of
// answering whether the credential is valid, so the caller can retry rather than reject.
// The caller owns the retry: the auth-proxy retries within its own timeout.
type ServiceUnavailableError struct {

	// RetryAfter is the delay from the Retry-After header; nil when it is missing or unparsable,
	// since a zero delay is valid and means retry immediately.
	RetryAfter *time.Duration
}

func (e *ServiceUnavailableError) Error() string {
	return "Identity endpoint is unavailable: 503"
}

// GetRetryAfterOrDefault returns the wait before the next attempt: the error's Retry-After, or the default
// when it is missing, capped at maxRetryAfter.
func (e *ServiceUnavailableError) GetRetryAfterOrDefault() time.Duration {
	if e.RetryAfter == nil {
		return defaultRetryAfter
	}
	return min(*e.RetryAfter, maxRetryAfter)
}

// IsServiceUnavailableError reports whether err is a ServiceUnavailableError.
func IsServiceUnavailableError(err error) bool {
	var unavailableErr *ServiceUnavailableError
	return stderrors.As(err, &unavailableErr)
}
