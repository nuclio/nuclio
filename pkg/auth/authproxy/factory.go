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
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/configReloader"
	"github.com/nuclio/nuclio/pkg/auth/jwtvalidator"
	"github.com/nuclio/nuclio/pkg/common"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioioclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
)

// AuthenticatorConfig holds the values NewAuthenticator needs; each topology reads only its own fields.
type AuthenticatorConfig struct {
	Mode      auth.ProxyMode
	AuthURL   string
	SigninURL string
	AuthKind  auth.Kind

	JWTCacheConfig *jwtvalidator.CacheConfig

	// reverseProxy mode
	StaticAuthConfig   auth.FunctionAuthConfig
	IssuerConfigPath   string
	IssuerPollInterval time.Duration

	// authOnly mode
	KubeconfigPath        string
	Namespace             string
	IssuerConfigMapPrefix string
}

// NewAuthenticator creates the topology-appropriate Authenticator for the configured mode.
func NewAuthenticator(parentLogger logger.Logger, config *AuthenticatorConfig) (Authenticator, error) {
	switch config.Mode {
	case auth.ProxyModeReverseProxy:
		// issuerConfig reloader is only relevant for reverseProxy mode, where the issuer.json file is mounted into the sidecar container; authOnly reads the issuer ConfigMap per request
		issuerConfigReloader, err := newIssuerReloader(parentLogger, config.StaticAuthConfig, config.IssuerConfigPath, config.IssuerPollInterval)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to create issuer config reloader")
		}

		// only an external-mode function validates tokens
		var jwtValidator *jwtvalidator.Validator
		if config.StaticAuthConfig.Mode == auth.AuthenticationModeExternal {
			jwtValidator = jwtvalidator.NewValidator(parentLogger, config.JWTCacheConfig)
		}
		return NewReverseProxyAuthenticator(parentLogger,
			config.AuthURL,
			config.SigninURL,
			config.AuthKind,
			config.StaticAuthConfig,
			issuerConfigReloader,
			jwtValidator)
	case auth.ProxyModeAuthOnly:
		clientConfig, err := common.GetClientConfig(config.KubeconfigPath)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to get client configuration")
		}
		nuclioClientSet, err := nuclioioclient.NewForConfig(clientConfig)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to create nuclio client set")
		}
		kubeClientSet, err := kubeclient.NewClientWithRetryFromConfig(clientConfig)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to create kube client set")
		}

		jwtValidator := jwtvalidator.NewValidator(parentLogger, config.JWTCacheConfig)
		return NewAuthOnlyAuthenticator(parentLogger,
			config.AuthURL,
			config.SigninURL,
			config.AuthKind,
			nuclioClientSet,
			kubeClientSet,
			config.Namespace,
			config.IssuerConfigMapPrefix,
			jwtValidator)
	default:
		return nil, errors.Errorf("Unknown auth-proxy mode: %s", config.Mode)
	}
}

func newIssuerReloader(parentLogger logger.Logger, staticAuthConfig auth.FunctionAuthConfig, issuerConfigPath string, issuerPollInterval time.Duration) (*configReloader.Reloader, error) {
	// only an external-mode function has an issuer file
	var issuerConfigReloader *configReloader.Reloader
	if staticAuthConfig.Mode == auth.AuthenticationModeExternal {
		var err error
		issuerConfigReloader, err = configReloader.NewReloader(context.Background(),
			parentLogger,
			issuerConfigPath,
			issuerPollInterval)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to create issuer config reloader")
		}
	}
	return issuerConfigReloader, nil
}
