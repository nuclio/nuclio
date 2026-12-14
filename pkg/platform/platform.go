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

package platform

import (
	"bufio"
	"context"
	"io"
	"time"

	"github.com/nuclio/nuclio/pkg/containerimagebuilderpusher"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platformconfig"
	"github.com/nuclio/nuclio/pkg/processor/build/runtime"

	"github.com/nuclio/opa-client"
)

type HealthCheckMode string

const (
	// HealthCheckModeInternalClient health check is performed by an internal client
	HealthCheckModeInternalClient HealthCheckMode = "internalClient"

	// HealthCheckModeExternal health check is performed by an outside entity
	HealthCheckModeExternal = "external"
)

// Platform defines the interface that any underlying function platform must provide for nuclio
// to run over it
type Platform interface {

	// Initialize Initializes the platform
	Initialize(ctx context.Context) error

	//
	// Function
	//

	// CreateFunctionBuild Build will locally build a processor image and return its name (or the error)
	CreateFunctionBuild(ctx context.Context, createFunctionBuildOptions *CreateFunctionBuildOptions) (*CreateFunctionBuildResult, error)

	// CreateFunction Deploy will deploy a processor image to the platform (optionally building it, if source is provided)
	CreateFunction(ctx context.Context, createFunctionOptions *CreateFunctionOptions) (*CreateFunctionResult, error)

	// EnrichFunctionConfig Enrich function config upon creating function
	EnrichFunctionConfig(ctx context.Context, functionConfig *functionconfig.Config) error

	// ValidateFunctionConfig Validate function config upon creating function
	ValidateFunctionConfig(ctx context.Context, functionConfig *functionconfig.Config) error

	// UpdateFunction will update a previously deployed function
	UpdateFunction(ctx context.Context, updateFunctionOptions *UpdateFunctionOptions) error

	// DeleteFunction will delete a previously deployed function
	DeleteFunction(ctx context.Context, deleteFunctionOptions *DeleteFunctionOptions) error

	// RedeployFunction will redeploy a previously deployed function
	RedeployFunction(ctx context.Context, redeployFunctionOptions *RedeployFunctionOptions) error

	// CreateFunctionInvocation will invoke a previously deployed function
	CreateFunctionInvocation(ctx context.Context, createFunctionInvocationOptions *CreateFunctionInvocationOptions) (*CreateFunctionInvocationResult, error)

	// GetFunctions will list existing functions
	GetFunctions(ctx context.Context, getFunctionsOptions *GetFunctionsOptions) ([]Function, error)

	// FilterFunctionsByPermissions will filter out some functions
	FilterFunctionsByPermissions(context.Context, *opaclient.PermissionOptions, []Function) ([]Function, error)

	// GetDefaultInvokeIPAddresses will return a list of ip addresses to be used by the platform to invoke a function
	GetDefaultInvokeIPAddresses() ([]string, error)

	// ProxyFunctionLogs return the function logs stream
	ProxyFunctionLogs(context.Context, interface{}) (io.ReadCloser, error)

	// GetDefaultProxyLogsSource returns the default proxy source for a platform
	GetDefaultProxyLogsSource() ProxyLogsSource

	// GetFunctionActiveReplicaNames returns function's active replica names (Pod / Container names)
	GetFunctionActiveReplicaNames(context.Context, Function, opaclient.PermissionOptions) ([]string, error)

	// GetFunctionAllReplicaNames returns all function replica names (active + old pods / containers)
	GetFunctionAllReplicaNames(context.Context, Function, opaclient.PermissionOptions, *TimeFilter) ([]string, error)

	// GetFunctionReplicaContainers returns function replica containers (Pod / Container names)
	GetFunctionReplicaContainers(context.Context, *functionconfig.Config, string) ([]string, error)

	//
	// Project
	//

	// CreateProject will probably create a new project
	CreateProject(ctx context.Context, createProjectOptions *CreateProjectOptions) error

	// UpdateProject will update a previously existing project
	UpdateProject(ctx context.Context, updateProjectOptions *UpdateProjectOptions) error

	// DeleteProject will delete a previously existing project
	DeleteProject(ctx context.Context, deleteProjectOptions *DeleteProjectOptions) error

	// GetProjects will list existing projects
	GetProjects(ctx context.Context, getProjectsOptions *GetProjectsOptions) ([]Project, error)

	// WaitForProjectResourcesDeletion waits for all the project's resources to be deleted
	WaitForProjectResourcesDeletion(ctx context.Context, projectMeta *ProjectMeta, duration time.Duration) error

	// GetFunctionProject returns project instance for specific function
	GetFunctionProject(ctx context.Context, functionConfig *functionconfig.Config) (Project, error)

	// 2PC project operations: the dedicated /api/follower/projects/* surface. Only a
	// platform actually driving that surface (kube, with Oris configured as leader) implements
	// these for real; every other platform returns ErrUnsupportedMethod.

	// PrepareCreateProject provisions a new project CRD (2PC step 1); not yet online.
	PrepareCreateProject(ctx context.Context, options *PrepareCreateProjectOptions) (*Project2PCState, error)

	// CommitCreateProject activates a provisioned project (2PC step 2) -> online.
	CommitCreateProject(ctx context.Context, options *CommitCreateProjectOptions) (*Project2PCState, error)

	// CommitUpdateProject applies a common-set update to an online project.
	CommitUpdateProject(ctx context.Context, options *CommitUpdateProjectOptions) (*Project2PCState, error)

	// PrepareDeleteProject marks a project deleting (2PC delete step 1); blocks new
	// logical resource creation but removes nothing yet.
	PrepareDeleteProject(ctx context.Context, options *PrepareDeleteProjectOptions) (*Project2PCState, error)

	// CommitDeleteProject purges the project CRD (2PC delete step 2).
	CommitDeleteProject(ctx context.Context, options *CommitDeleteProjectOptions) (*Project2PCState, error)

	// ListProjectStates lists this follower's project states for the leader's
	// reconciliation sweep.
	ListProjectStates(ctx context.Context, options *ListProjectStatesOptions) (*Project2PCStatesPage, error)

	// GetProjectState returns this follower's state for a single project, for the leader's
	// CAS-witness refresh between reconciliation sweeps.
	GetProjectState(ctx context.Context, options *GetProjectStateOptions) (*Project2PCState, error)

	// GetProjectTrustedIssuers returns the sorted names of the project's trusted issuers, to callers allowed to
	// create functions in the project.
	GetProjectTrustedIssuers(ctx context.Context, options *GetProjectTrustedIssuersOptions) ([]string, error)

	//
	// Function event
	//

	// CreateFunctionEvent will create a new function event that can later be used as a template from
	// which to invoke functions
	CreateFunctionEvent(ctx context.Context, createFunctionEventOptions *CreateFunctionEventOptions) error

	// UpdateFunctionEvent will update a previously existing function event
	UpdateFunctionEvent(ctx context.Context, updateFunctionEventOptions *UpdateFunctionEventOptions) error

	// DeleteFunctionEvent will delete a previously existing function event
	DeleteFunctionEvent(ctx context.Context, deleteFunctionEventOptions *DeleteFunctionEventOptions) error

	// GetFunctionEvents will list existing function events
	GetFunctionEvents(ctx context.Context, getFunctionEventsOptions *GetFunctionEventsOptions) ([]FunctionEvent, error)

	// FilterFunctionEventsByPermissions will filter out some function events
	FilterFunctionEventsByPermissions(context.Context, *opaclient.PermissionOptions, []FunctionEvent) ([]FunctionEvent, error)

	//
	// API Gateway
	//

	// CreateAPIGateway creates and deploy APIGateway
	CreateAPIGateway(ctx context.Context, createAPIGatewayOptions *CreateAPIGatewayOptions) error

	// UpdateAPIGateway will update a previously deployed api gateway
	UpdateAPIGateway(ctx context.Context, updateAPIGatewayOptions *UpdateAPIGatewayOptions) error

	// DeleteAPIGateway will delete a previously deployed api gateway
	DeleteAPIGateway(ctx context.Context, deleteAPIGatewayOptions *DeleteAPIGatewayOptions) error

	// GetAPIGateways will list existing api gateways
	GetAPIGateways(ctx context.Context, getAPIGatewaysOptions *GetAPIGatewaysOptions) ([]APIGateway, error)

	// FilterAPIGatewaysByPermissions will filter out some API gateways
	FilterAPIGatewaysByPermissions(context.Context, *opaclient.PermissionOptions, []APIGateway) ([]APIGateway, error)

	//
	// Misc
	//

	// SetExternalIPAddresses configures the IP addresses invocations will use.
	// If this is not invoked, each platform will try to discover these addresses automatically
	SetExternalIPAddresses(externalIPAddresses []string) error

	// GetExternalIPAddresses returns the external IP addresses invocations will use.
	// These addresses are either set through SetExternalIPAddresses or automatically discovered
	GetExternalIPAddresses() ([]string, error)

	SetImageNamePrefixTemplate(string)

	GetImageNamePrefixTemplate() string

	RenderImageNamePrefixTemplate(projectName string, functionName string) (string, error)

	// GetScaleToZeroConfiguration returns scale to zero configuration
	GetScaleToZeroConfiguration() *platformconfig.ScaleToZero

	// GetDisableDefaultHttpTrigger returns if creation of default http trigger is disabled
	GetDisableDefaultHttpTrigger() bool

	// IsFunctionAuthenticationEnabled returns whether behind-Service function authentication is enabled
	IsFunctionAuthenticationEnabled() bool

	// GetAllowedAuthenticationModes returns allowed authentication modes
	GetAllowedAuthenticationModes() []string

	// MigrateFunctionAuthentication moves authentication from the api gateways onto the functions' HTTP
	// triggers. Runs in the background on startup, idempotent.
	MigrateFunctionAuthentication(ctx context.Context)

	// GetNamespaces returns all the namespaces in the platform
	GetNamespaces(context.Context) ([]string, error)

	// GetHealthCheckMode returns the healthcheck mode the platform requires
	GetHealthCheckMode() HealthCheckMode

	// GetName returns the platform name
	GetName() string

	// InitializeContainerBuilder initializes the container builder, if not already initialized
	InitializeContainerBuilder() error

	// BuildAndPushContainerImage builds container image and pushes it into container registry
	BuildAndPushContainerImage(ctx context.Context, buildOptions *containerimagebuilderpusher.BuildOptions) error

	// GetOnbuildStages Get Onbuild stage for multistage builds
	GetOnbuildStages(onbuildArtifacts []runtime.Artifact) ([]string, error)

	// TransformOnbuildArtifactPaths Change Onbuild artifact paths depending on the type of the builder used
	TransformOnbuildArtifactPaths(onbuildArtifacts []runtime.Artifact) (map[string]string, error)

	// GetOnbuildImageRegistry returns onbuild base registry
	GetOnbuildImageRegistry(registry string, runtime runtime.Runtime) (string, error)

	// GetBaseImageRegistry returns base image registry
	GetBaseImageRegistry(registry string, runtime runtime.Runtime) (string, error)

	// GetBaseImage returns the base image resolved for the runtime (explicit or default)
	GetBaseImage(runtime runtime.Runtime) string

	// GetRegistryKind returns platform registry kind
	GetRegistryKind() string

	// SaveFunctionDeployLogs Save build logs from platform logger to function store or k8s
	SaveFunctionDeployLogs(ctx context.Context, functionName, namespace string) error

	// GetProcessorLogsAndBriefError Parse and construct a function processor logs and brief error
	GetProcessorLogsAndBriefError(scanner *bufio.Scanner) (string, string)

	// GetContainerBuilderKind returns the container-builder kind
	GetContainerBuilderKind() string

	// GetRuntimeBuildArgs returns the runtime specific build arguments
	GetRuntimeBuildArgs(runtime runtime.Runtime) map[string]string

	// GetConfig returns platform config
	GetConfig() *platformconfig.Config

	// GetFunctionScrubber returns function config scrubber
	GetFunctionScrubber() *functionconfig.Scrubber

	// GetAPIGatewayScrubber returns function config scrubber
	GetAPIGatewayScrubber() *APIGatewayScrubber
	//
	// OPA
	//

	// QueryOPAFunctionPermissions queries opa permissions for a certain function
	QueryOPAFunctionPermissions(ctx context.Context, projectName, functionName string, action opaclient.Action, permissionOptions *opaclient.PermissionOptions) (bool, error)
}
