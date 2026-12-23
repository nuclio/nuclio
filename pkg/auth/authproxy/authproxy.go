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

// Package authproxy holds the auth-proxy sidecar's decision logic, shared by both topologies:
// the running-function reverse proxy (static settings) and the DLX-side authOnly endpoint
// (settings resolved per request from the function CRD).
package authproxy

import (
	"context"
	"crypto/subtle"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/factory"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"golang.org/x/crypto/bcrypt"
)

// newAuthInstance creates an auth client for the given kind, configured against authURL.
// Returns an error for kinds that do not use Iguazio-style URL verification (e.g. KindNop).
func newAuthInstance(parentLogger logger.Logger, authURL string, authKind auth.Kind) (auth.Auth, error) {
	authConfig := auth.NewConfig(authKind)
	switch authKind {
	case auth.KindIguazio, auth.KindIguazioV4:
		if authConfig.Iguazio == nil {
			return nil, errors.Errorf("auth kind %q does not support URL-based verification", authKind)
		}
		authConfig.Iguazio.VerificationURL = authURL
		authConfig.Iguazio.Timeout = AuthTimeout
	default:
	}
	return factory.NewAuth(parentLogger, authConfig), nil
}

// abstractAuthenticator holds the shared authentication logic embedded by every topology. Given a resolved
// auth.FunctionAuthConfig it verifies basicAuth locally, calls the auth-url for api/browser, and always fails closed on error.
type abstractAuthenticator struct {
	logger         logger.Logger
	auth           auth.Auth
	signinURL      *url.URL
	authURLRetries int
}

// newAbstractAuthenticator builds the shared decision logic. authURL is guaranteed non-empty by the
// caller for any mode that delegates to the auth-url (api/browser); basicAuth/none modes never reach
// callAuthURL so the auth instance is effectively unused for them.
func newAbstractAuthenticator(parentLogger logger.Logger,
	authURL, signinURL string,
	authKind auth.Kind,
	authURLRetries int) (*abstractAuthenticator, error) {
	parsed, err := url.Parse(signinURL)
	if err != nil {
		return nil, errors.Wrapf(err, "Failed to parse sign-in URL")
	}
	authInstance, err := newAuthInstance(parentLogger, authURL, authKind)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create auth instance")
	}
	return &abstractAuthenticator{
		logger:         parentLogger,
		auth:           authInstance,
		signinURL:      parsed,
		authURLRetries: authURLRetries,
	}, nil
}

// decide applies the verdict for the resolved authConfig, writing the rejection response itself on failure.
func (a *abstractAuthenticator) decide(responseWriter http.ResponseWriter, request *http.Request, authConfig auth.FunctionAuthConfig) bool {
	switch authConfig.Mode {
	case auth.AuthenticationModeNone:
		a.logger.Info("Authentication disabled, allowing request")
		return true
	case auth.AuthenticationModeBasicAuth:
		return a.verifyBasicAuth(responseWriter, request, authConfig)
	case auth.AuthenticationModeAPI:
		return a.callAuthURL(responseWriter, request, false)
	case auth.AuthenticationModeBrowser:
		return a.callAuthURL(responseWriter, request, true)
	default:
		a.logger.WarnWith("Unknown authentication mode, failing closed",
			"mode", authConfig.Mode)
		http.Error(responseWriter, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return false
	}
}

// verifyBasicAuth checks HTTP Basic credentials locally (never delegated to the auth-url).
// reverseProxy mode: (when a bcrypt hash is present) the incoming password is verified against it.
// authOnly mode: (where the password is ephemeral) a constant-time string comparison is used.
func (a *abstractAuthenticator) verifyBasicAuth(responseWriter http.ResponseWriter, request *http.Request, authConfig auth.FunctionAuthConfig) bool {
	username, password, ok := request.BasicAuth()
	if ok && subtle.ConstantTimeCompare([]byte(username), []byte(authConfig.BasicAuthUsername)) == 1 {
		var passwordMatch bool
		if authConfig.BasicAuthPasswordHash != nil {
			passwordMatch = bcrypt.CompareHashAndPassword(authConfig.BasicAuthPasswordHash, []byte(password)) == nil
		} else {
			passwordMatch = subtle.ConstantTimeCompare([]byte(password), []byte(authConfig.BasicAuthPassword)) == 1
		}
		if passwordMatch {
			return true
		}
	}

	responseWriter.Header().Set("WWW-Authenticate", `Basic realm="Authentication Required"`)
	http.Error(responseWriter, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
	return false
}

// callAuthURL validates the credential against the auth-url with a bounded timeout, failing
// closed on any error: 401 for api, 302 to the sign-in URL for browser.
func (a *abstractAuthenticator) callAuthURL(responseWriter http.ResponseWriter, request *http.Request, browser bool) bool {
	ctx, cancel := context.WithTimeout(request.Context(), AuthTimeout)
	defer cancel()

	// Retrying here keeps the sleeps inside AuthTimeout and leaves the shared pkg/auth callers untouched.
	session, err := a.authenticateWithRetry(ctx, request)
	if err != nil {
		a.logger.WarnWithCtx(ctx,
			"Authentication failed, rejecting request",
			"browser", browser,
			"err", err.Error())

		// An overloaded auth-url says nothing about the credential, so it is neither a 401 nor a sign-in redirect.
		if auth.IsServiceUnavailableError(err) {
			a.rejectUnavailable(responseWriter)
			return false
		}
		a.reject(responseWriter, request, browser)
		return false
	}

	a.applyIdentityHeaders(request, session)
	return true
}

// reject writes the mode-appropriate rejection response.
func (a *abstractAuthenticator) reject(responseWriter http.ResponseWriter, request *http.Request, browser bool) {
	if browser {
		a.logger.InfoWith("Redirecting to sign-in URL", "signinURL", a.signinURL.String())
		http.Redirect(responseWriter, request, a.buildSigninRedirect(request), http.StatusFound)
		return
	}
	http.Error(responseWriter, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
}

// rejectUnavailable answers 503 so the caller can tell overload from bad credentials.
func (a *abstractAuthenticator) rejectUnavailable(responseWriter http.ResponseWriter) {
	http.Error(responseWriter, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
}

// applyIdentityHeaders forwards the authenticated identity to the upstream on the request headers.
func (a *abstractAuthenticator) applyIdentityHeaders(request *http.Request, session auth.Session) {
	if session == nil {
		return
	}
	if username := session.GetUsername(); username != "" {
		request.Header.Set(headers.RemoteUser, username)
	}
	if userID := session.GetUserID(); userID != "" {
		request.Header.Set(headers.UserID, userID)
	}
	if groupIDs := session.GetGroupIDs(); len(groupIDs) > 0 {
		request.Header.Set(headers.UserGroupIds, strings.Join(groupIDs, ","))
	}
}

// buildSigninRedirect returns the sign-in URL with the original request URL attached as the rd query param.
// The URL is parsed once at construction time; here we clone it to avoid mutating the cached value.
func (a *abstractAuthenticator) buildSigninRedirect(request *http.Request) string {
	cloned := *a.signinURL
	query := cloned.Query()
	query.Set("rd", originalURL(request))
	cloned.RawQuery = query.Encode()
	return cloned.String()
}

// originalURL reconstructs the externally requested URL for use as the rd= redirect target.
// The scheme is always https: browser mode requires Secure cookies, which browsers only send
// over HTTPS regardless of the proxy or ingress in front.
func originalURL(request *http.Request) string {
	host := request.Host
	if forwardedHost := request.Header.Get(headers.ForwardHost); forwardedHost != "" {
		host = forwardedHost
	}
	return fmt.Sprintf("https://%s%s", host, request.URL.RequestURI())
}

// authenticateWithRetry authenticates against the auth-url with a bounded timeout, retrying on 503 ServiceUnavailable errors.
func (a *abstractAuthenticator) authenticateWithRetry(ctx context.Context, request *http.Request) (session auth.Session, err error) {
	session, err = a.auth.Authenticate(request.WithContext(ctx), &auth.Options{})

	// retry only on 503 ServiceUnavailable errors; other errors (including 401 Unauthorized) are not retried
	var unavailableErr *auth.ServiceUnavailableError
	if !stderrors.As(err, &unavailableErr) {
		return session, err
	}

	retryAfter := retryAfterOrDefault(unavailableErr)
	time.Sleep(retryAfter)

	retries := 0
	retryErr := common.RetryUntilSuccessful(AuthTimeout, retryAfter, func() bool {
		// if the request was canceled or timed out, stop retrying and return the context error
		if ctx.Err() != nil {
			return true
		}

		retries++
		a.logger.WarnWithCtx(ctx,
			"Auth-url is unavailable, retrying",
			"retry", retries,
			"retries", a.authURLRetries,
			"retryAfter", retryAfter.String())

		session, err = a.auth.Authenticate(request.WithContext(ctx), &auth.Options{})
		return !auth.IsServiceUnavailableError(err) || retries >= a.authURLRetries
	})

	if mappedErr := a.mapAuthError(ctx, err, retryErr, retries); mappedErr != nil {
		return nil, mappedErr
	}
	return session, err
}

// mapAuthError maps the outcome of the retry loop to a final error for the caller.
func (a *abstractAuthenticator) mapAuthError(ctx context.Context, err error, retryErr error, retries int) error {
	switch {
	case stderrors.Is(ctx.Err(), context.DeadlineExceeded):
		return errors.Wrapf(&auth.ServiceUnavailableError{}, "Timed out retrying the auth-url after %d retries", retries)
	case ctx.Err() != nil:
		return errors.Wrap(ctx.Err(), "Request was canceled while retrying the auth-url")
	case retryErr != nil:
		return errors.Wrapf(err, "Failed to authenticate auth-url with retries: %s", retryErr.Error())
	}

	if auth.IsServiceUnavailableError(err) {
		return errors.Wrapf(err, "Auth-url is still unavailable after %d retries", a.authURLRetries)
	}
	return nil
}

// retryAfterOrDefault returns the sleep before the next attempt: the error's Retry-After, or the default
// when it is missing, capped at maxRetryAfter.
func retryAfterOrDefault(unavailableErr *auth.ServiceUnavailableError) time.Duration {
	retryAfter := unavailableErr.RetryAfter
	if retryAfter <= 0 {
		retryAfter = defaultRetryAfter
	}
	return min(retryAfter, maxRetryAfter)
}
