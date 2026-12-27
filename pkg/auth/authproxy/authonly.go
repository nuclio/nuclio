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

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/auth/configReloader"
	"github.com/nuclio/nuclio/pkg/auth/jwtvalidator"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	kubeclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/kube"
	nuclioioclient "github.com/nuclio/nuclio/pkg/platform/kube/clients/nuclio/clientset/versioned"

	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// authOnlyAuthenticator serves the DLX (authOnly) topology: a single sidecar guards every scaled-to-zero
// function, so it resolves each request's auth config from the target function's CRD (fresh, no cache).
// The target is named on the request, so a caller holding only a name sets that header itself.
type authOnlyAuthenticator struct {
	*abstractAuthenticator
	nuclioClientSet nuclioioclient.Interface
	kubeClientSet   kubeclient.Client
	scrubber        *functionconfig.Scrubber
	namespace       string

	// issuerConfigMapPrefix is the platform-configured prefix of the per-project trusted issuers ConfigMap name
	issuerConfigMapPrefix string
}

// NewAuthOnlyAuthenticator creates an authenticator that resolves auth config per request from the function
// CRD, serving the sidecar's /auth endpoint. The kube client is used to restore scrubbed credentials
// (e.g. the basicAuth password, stored as a $ref: to the function's dedicated Secret).
func NewAuthOnlyAuthenticator(parentLogger logger.Logger,
	authURL string,
	signinURL string,
	authKind auth.Kind,
	nuclioClientSet nuclioioclient.Interface,
	kubeClientSet kubeclient.Client,
	namespace string,
	issuerConfigMapPrefix string,
	jwtValidator *jwtvalidator.Validator) (Authenticator, error) {
	parentLogger.InfoWith("Creating auth-only authenticator", "authURL", authURL, "signinURL", signinURL, "namespace", namespace)
	abstract, err := newAbstractAuthenticator(parentLogger, authURL, signinURL, authKind, jwtValidator)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to create abstract authenticator")
	}
	return &authOnlyAuthenticator{
		abstractAuthenticator: abstract,
		nuclioClientSet:       nuclioClientSet,
		kubeClientSet:         kubeClientSet,

		// sensitive-field regexes are only needed for scrubbing; restoring just replaces $ref:
		// placeholders from the function's Secret, so nil is fine here
		scrubber:              functionconfig.NewScrubber(parentLogger, nil, kubeClientSet),
		namespace:             namespace,
		issuerConfigMapPrefix: issuerConfigMapPrefix,
	}, nil
}

// Authenticate resolves the target function from the request header, then authenticates against it.
func (a *authOnlyAuthenticator) Authenticate(responseWriter http.ResponseWriter, request *http.Request) bool {
	functionName, valid := a.getTargetFunctionName(responseWriter, request)
	if !valid {
		return false
	}
	return a.authenticateTarget(responseWriter, request, functionName)
}

// getTargetFunctionName reads the target function name from the request header. When it is missing or invalid,
// it writes the rejection response itself and returns false.
func (a *authOnlyAuthenticator) getTargetFunctionName(responseWriter http.ResponseWriter, request *http.Request) (string, bool) {
	functionName := request.Header.Get(headers.TargetFunctionName)
	if functionName == "" {

		// can't determine the target -> fail closed
		a.logger.Warn("Target function name header is missing, failing closed")
		http.Error(responseWriter, "Forbidden", http.StatusForbidden)
		return "", false
	}

	// the name comes from a request header, so it must be a valid function name before it is used or logged
	if errs := validation.IsDNS1123Label(functionName); len(errs) > 0 {
		a.logger.WarnWithCtx(request.Context(), "Target function name header is invalid, failing closed")
		http.Error(responseWriter, "Forbidden", http.StatusForbidden)
		return "", false
	}
	return functionName, true
}

// authenticateTarget authenticates the request against the named target function, resolving its
// auth config from the function CRD.
func (a *authOnlyAuthenticator) authenticateTarget(responseWriter http.ResponseWriter, request *http.Request, functionName string) bool {
	authConfig, err := a.getAuthSpec(request.Context(), functionName)
	if err != nil {

		// can't determine the mode -> fail closed
		a.logger.WarnWithCtx(request.Context(),
			"Failed to resolve function auth config, failing closed",
			"functionName", functionName,
			"err", err.Error())
		http.Error(responseWriter, "Forbidden", http.StatusForbidden)
		return false
	}

	// only external mode needs the project's trusted issuer; it is read on every request
	var issuer *configReloader.Config
	if authConfig.Mode == auth.AuthenticationModeExternal {
		issuer, err = a.getIssuer(request.Context(), authConfig)
		if err != nil {

			// can't determine the issuer -> fail closed
			a.logger.WarnWithCtx(request.Context(),
				"Failed to resolve function issuer, failing closed",
				"functionName", functionName,
				"err", errors.GetErrorStackString(err, -1))
			http.Error(responseWriter, "Forbidden", http.StatusForbidden)
			return false
		}
	}
	return a.decide(responseWriter, request, authConfig, issuer)
}

// getAuthSpec reads the target function's CRD and extracts its auth config. For basicAuth it restores scrubbed
// credentials from the function's dedicated Secret, and for external mode it adds the function's project name.
func (a *authOnlyAuthenticator) getAuthSpec(ctx context.Context, functionName string) (auth.FunctionAuthConfig, error) {
	function, err := a.nuclioClientSet.
		NuclioV1beta1().
		NuclioFunctions(a.namespace).
		Get(ctx, functionName, metav1.GetOptions{})
	if err != nil {
		return auth.FunctionAuthConfig{}, errors.Wrapf(err, "Failed to get function %s", functionName)
	}

	authConfig, err := functionAuthConfigFromSpec(&function.Spec)
	if err != nil {
		return auth.FunctionAuthConfig{}, errors.Wrapf(err, "Failed to read auth config for function %s", functionName)
	}

	switch authConfig.Mode {
	case auth.AuthenticationModeBasicAuth:
		// the scrubber is only needed for basicAuth: it replaces $ref: placeholders with the real
		// credentials stored in the function's dedicated Secret; other modes have no sensitive fields
		functionConfig := &functionconfig.Config{
			Meta: functionconfig.Meta{
				Name:      function.Name,
				Namespace: function.Namespace,
			},
			Spec: function.Spec,
		}
		restoredConfig, err := a.scrubber.RestoreFunctionConfig(ctx, functionConfig, common.KubePlatformName)
		if err != nil {
			return auth.FunctionAuthConfig{}, errors.Wrapf(err, "Failed to restore function %s secrets", functionName)
		}
		authConfig, err = functionAuthConfigFromSpec(&restoredConfig.Spec)
		if err != nil {
			return auth.FunctionAuthConfig{}, errors.Wrapf(err, "Failed to read auth config for function %s", functionName)
		}
	case auth.AuthenticationModeExternal:
		authConfig.ProjectName = function.Labels[common.NuclioResourceLabelKeyProjectName]
		// projectName is required for external-mode functions, since the trusted issuers ConfigMap is per-project
		if authConfig.ProjectName == "" {
			return auth.FunctionAuthConfig{}, errors.Errorf("Failed to resolve project name for function %s", functionName)
		}
	}
	return authConfig, nil
}

// getIssuer reads the external-mode function's trusted issuer entry. The issuers of a project live in one
// ConfigMap, named after the platform-configured prefix and the project name, with a key per issuer named after it.
func (a *authOnlyAuthenticator) getIssuer(ctx context.Context, functionAuthConfig auth.FunctionAuthConfig) (*configReloader.Config, error) {
	configMapName := auth.IssuerConfigMapName(a.issuerConfigMapPrefix, functionAuthConfig.ProjectName)
	configMap, err := a.kubeClientSet.GetConfigMap(ctx, a.namespace, configMapName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errors.Wrapf(err, "Issuers ConfigMap of the project is missing (project=%s, configMap=%s)",
				functionAuthConfig.ProjectName,
				configMapName)
		}
		return nil, errors.Wrapf(err, "Failed to get issuers ConfigMap %s", configMapName)
	}

	issuerContent, found := configMap.Data[functionAuthConfig.ExternalIssuer]
	if !found {
		return nil, errors.Errorf("Issuer is not defined in the project (project=%s, issuer=%s)",
			functionAuthConfig.ProjectName,
			functionAuthConfig.ExternalIssuer)
	}

	issuer, err := configReloader.ParseConfig([]byte(issuerContent))
	if err != nil {
		return nil, errors.Wrapf(err, "Failed to read issuer entry (project=%s, issuer=%s)",
			functionAuthConfig.ProjectName,
			functionAuthConfig.ExternalIssuer)
	}
	return issuer, nil
}

// functionAuthConfigFromSpec resolves the authentication config from the function's HTTP trigger.
func functionAuthConfigFromSpec(spec *functionconfig.Spec) (auth.FunctionAuthConfig, error) {
	httpTrigger, err := functionconfig.GetHTTPTrigger(spec.Triggers)
	if err != nil {
		// no HTTP trigger - nothing to authenticate
		return auth.FunctionAuthConfig{Mode: auth.AuthenticationModeNone}, nil
	}
	return auth.FunctionAuthConfigFromAttributes(httpTrigger.Attributes, auth.AuthenticationModeNone)
}
