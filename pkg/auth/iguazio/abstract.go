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
	"crypto/tls"
	stderrors "errors"
	"net/http"
	"strings"
	"time"

	authpkg "github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"k8s.io/apimachinery/pkg/util/cache"
)

const (
	IguazioUsernameLabel                          string = "iguazio.com/username"
	IguazioDomainLabel                            string = "iguazio.com/domain"
	IguazioVerificationAndDataEnrichmentURLSuffix string = "_enrich_data"
	OAuth2ProxyCookie                                    = "_oauth2_proxy"
)

type AbstractAuth struct {
	Logger     logger.Logger
	HttpClient *http.Client
	Cache      *cache.LRUExpireCache

	config        *authpkg.Config
	authenticator Authenticator
}

func NewAbstractAuth(logger logger.Logger, config *authpkg.Config, authenticator Authenticator) *AbstractAuth {
	return &AbstractAuth{
		Logger: logger.GetChild("iguazio-auth"),
		config: config,
		Cache:  cache.NewLRUExpireCache(config.Iguazio.CacheSize),
		HttpClient: &http.Client{
			Timeout: config.Iguazio.Timeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: config.Iguazio.SkipTLSVerification},
			},
		},
		authenticator: authenticator,
	}
}

func (a *AbstractAuth) Authenticate(request *http.Request, options *authpkg.Options) (authpkg.Session, error) {

	// Get authentication parameters from the request
	authParams, err := a.authenticator.GetAuthParameters(request, options)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get authentication parameters")
	}

	cacheKey, err := authParams.GenerateCacheKey()
	if err == nil {
		// Attempt to retrieve the session
		if cachedSession := a.getFromCacheWithTypeCheck(cacheKey); cachedSession != nil {
			return cachedSession, nil
		}
	}

	session, err := a.authenticateWithRetry(request.Context(), request, authParams)
	if err != nil {
		return nil, err
	}

	a.updateCache(authParams, session)

	return session, nil
}

func (a *AbstractAuth) Middleware(options *authpkg.Options) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			session, err := a.Authenticate(r, options)
			if err != nil {
				a.Logger.WarnWithCtx(ctx,
					"Authentication failed",
					"err", errors.GetErrorStackString(err, 10))

				// an overloaded identity service says nothing about the credential
				if authpkg.IsServiceUnavailableError(err) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			a.Logger.DebugWithCtx(ctx,
				"Successfully authenticated incoming request",
				"sessionUsername", session.GetUsername())
			enrichedCtx := context.WithValue(ctx, authpkg.IguazioContextKey, session)
			next.ServeHTTP(w, r.WithContext(enrichedCtx))
		})
	}
}

// authenticateOnce sends one identity request and builds the session from its response.
func (a *AbstractAuth) authenticateOnce(request *http.Request, authParams *AuthParameters) (authpkg.Session, error) {
	resp, err := a.constructAndSendIdentityRequest(authParams)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to construct and send identity request")
	}
	defer resp.Body.Close() //nolint: errcheck

	// Validate the status code of the response
	if err = a.authenticator.ValidateResponse(resp); err != nil {
		a.Logger.WarnWithCtx(request.Context(),
			"Authentication failed",
			"authorizationHeaderLength", len(authParams.authorizationHeader),
			"cookieHeaderLength", len(authParams.cookieHeader),
			"statusCode", resp.StatusCode,
			"err", err.Error())
		return nil, errors.Wrap(err, "Authentication failed")
	}

	// Extract the session from the response
	session, err := a.authenticator.BuildSessionFromResponse(resp, authParams)
	if err != nil {
		a.Logger.WarnWithCtx(request.Context(),
			"Failed to extract session from response",
			"err", err.Error())
		return nil, errors.Wrap(err, "Failed to extract session from response")
	}

	return session, nil
}

// authenticateWithRetry authenticates, retrying only on 503 ServiceUnavailable errors. Success and any other
// error (including 401 Unauthorized) are returned as is. The wait before each retry follows the latest
// Retry-After and ends early when ctx is done; retrying stops once Iguazio.RetryTimeout, counted from the
// first 503, expires.
func (a *AbstractAuth) authenticateWithRetry(ctx context.Context,
	request *http.Request,
	authParams *AuthParameters) (authpkg.Session, error) {
	retryTimeoutTimer := time.NewTimer(a.config.Iguazio.RetryTimeout)
	defer retryTimeoutTimer.Stop()

	// retries is used only for logging and error messages, so it starts at 1 to match the first attempt.
	for retries := 1; ; retries++ {
		session, err := a.authenticateOnce(request, authParams)

		var unavailableErr *authpkg.ServiceUnavailableError
		if !stderrors.As(err, &unavailableErr) {
			if err != nil {
				if ctxErr := a.contextError(ctx, retries); ctxErr != nil {
					return nil, ctxErr
				}
			}
			return session, err
		}

		// zero disables retrying
		if a.config.Iguazio.RetryTimeout <= 0 {
			return nil, errors.Wrapf(err, "Identity service is still unavailable after %d retries", retries)
		}

		// wait before retrying, get the retry waiting time from the Retry-After header
		retryAfter := unavailableErr.GetRetryAfterOrDefault()
		waitTimer := time.NewTimer(retryAfter)
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			return nil, a.contextError(ctx, retries)
		case <-retryTimeoutTimer.C:
			waitTimer.Stop()
			return nil, errors.Wrapf(err, "Identity service is still unavailable after %d retries", retries)
		case <-waitTimer.C:
			a.Logger.WarnWithCtx(ctx,
				"Identity service is unavailable, retrying",
				"retry", retries+1,
				"retryAfter", retryAfter.String(),
				"retryTimeout", a.config.Iguazio.RetryTimeout.String())
		}
	}
}

func (a *AbstractAuth) constructAndSendIdentityRequest(authParams *AuthParameters) (*http.Response, error) {
	req, err := a.buildIdentityRequest(authParams)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to build identity request")
	}

	resp, err := a.performHTTPRequest(authParams.ctx, req)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to perform request to identity service")
	}
	return resp, nil
}

func (a *AbstractAuth) performHTTPRequest(ctx context.Context, request *http.Request) (*http.Response, error) {
	var lastResponse *http.Response
	var lastError error
	var err error

	if err := common.RetryUntilSuccessfulOnErrorPatterns(
		time.Second*60,
		time.Second*3,
		[]string{

			// usually when service is not up yet
			"EOF",
			"connection reset by peer",

			// tl;dr: we should actively retry on such errors, because Go won't as request might not be idempotent
			"server closed idle connection",
		},
		func(retryCounter int) (string, error) {

			// stop now if context is done
			if err := ctx.Err(); err != nil {
				return "", errors.Wrap(err, "Context is done")
			}

			if retryCounter > 0 {
				a.Logger.WarnWithCtx(ctx,
					"Retrying authentication HTTP request",
					"retryCounter", retryCounter,
					"lastError", lastError)
			}

			// Send the HTTP request
			lastResponse, err = a.HttpClient.Do(request)
			if err != nil {
				lastError = err
				return err.Error(), errors.Wrap(err, "Failed to send HTTP request")
			}
			return "", nil
		}); err != nil {
		return lastResponse, errors.Wrap(err, "Failed to perform HTTP request")
	}

	return lastResponse, nil
}

func (a *AbstractAuth) GetConfig() *authpkg.Config {
	return a.config
}

func (a *AbstractAuth) Kind() authpkg.Kind {
	return a.config.Kind
}

func (a *AbstractAuth) getFromCacheWithTypeCheck(cacheKey [32]byte) authpkg.Session {
	if cacheData, found := a.Cache.Get(cacheKey); found {
		if typedSession, ok := a.authenticator.VerifySessionType(cacheData); ok {
			return typedSession
		}
	}
	return nil
}

func (a *AbstractAuth) updateCache(authParams *AuthParameters, session authpkg.Session) {
	cacheKey, err := authParams.GenerateCacheKey()
	if err != nil {
		// if no cache key is provided, do not cache the session
		return
	}
	if session == nil {
		a.Logger.WarnWithCtx(authParams.ctx,
			"Session is nil, not caching",
			"cacheKey", cacheKey)
		return
	}

	// check expiry date in the authentication header
	expirationTimeout, err := authParams.TimeUntilExpiration(a.GetConfig().Iguazio.CacheExpirationTimeout)
	if err != nil {
		a.Logger.WarnWithCtx(authParams.ctx,
			"Failed to get time until expiration, not caching",
			"err", err.Error())
		return
	}

	a.Cache.Add(cacheKey, session, expirationTimeout)
}

// buildIdentityRequest creates the HTTP request to the identity service
func (a *AbstractAuth) buildIdentityRequest(authParams *AuthParameters) (*http.Request, error) {
	method := a.GetConfig().Iguazio.VerificationMethod
	if method == "" {
		method = http.MethodGet
	}

	req, err := http.NewRequestWithContext(authParams.ctx, method, authParams.verificationURL, nil)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create identity request")
	}

	if authParams.authorizationHeader != "" {
		req.Header.Set(headers.AuthorizationHeader, authParams.authorizationHeader)
	}

	if authParams.cookieHeader != "" {
		req.Header.Set(headers.CookieHeader, authParams.cookieHeader)
	}

	// forward the caller's authenticator kind so the endpoint validates the actual credential
	// with the right validator (e.g. "sa" for a service-account token); the endpoint still
	// validates the credential itself, so a forged kind cannot bypass the check.
	if authParams.authenticatorKind != "" {
		req.Header.Set(headers.IguazioAuthenticatorKind, authParams.authenticatorKind)
	}

	return req, nil
}

// contextError maps a finished context to the error the caller acts on: a deadline stays a 503 so the client can
// tell a slow identity service from bad credentials, a cancellation does not. Nil when ctx is still live.
func (a *AbstractAuth) contextError(ctx context.Context, retries int) error {
	switch {
	case stderrors.Is(ctx.Err(), context.DeadlineExceeded):
		return errors.Wrapf(&authpkg.ServiceUnavailableError{}, "Timed out waiting for the identity service after %d retries", retries)
	case ctx.Err() != nil:
		return errors.Wrap(ctx.Err(), "Request was canceled while waiting for the identity service")
	}
	return nil
}



type AbstractSession struct {
	Username string
	UserID   string
	GroupIDs []string
}

func (a *AbstractSession) GetUsername() string {
	return a.Username
}

func (a *AbstractSession) GetGroupIDs() []string {
	return a.GroupIDs
}

func (a *AbstractSession) CompileAuthorizationHeader() string {
	return ""
}

func (a *AbstractSession) GetUserID() string {
	return a.UserID
}

func (a *AbstractSession) GetPassword() string {
	return ""
}

func (a *AbstractSession) GetUserLabels() map[string]string {
	labels := make(map[string]string)
	fullUsername := a.GetUsername()
	// split email usernames to name and domain because '@' is an invalid character in kubernetes labels
	if strings.Contains(fullUsername, "@") {
		split := strings.Split(fullUsername, "@")
		labels[IguazioUsernameLabel] = split[0]
		labels[IguazioDomainLabel] = split[1]
	} else {
		labels[IguazioUsernameLabel] = fullUsername
	}
	return labels
}
