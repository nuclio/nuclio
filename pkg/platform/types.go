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
	"context"
	"fmt"
	"net/http"
	"reflect"
	"time"

	"github.com/nuclio/nuclio/pkg/auth"
	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/functionconfig"
	"github.com/nuclio/nuclio/pkg/platform/kube/ingress"
	"github.com/nuclio/nuclio/pkg/platformconfig"

	"github.com/elastic/go-elasticsearch/v9/typedapi/types"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/opa-client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

//
// Auth
//

type AuthConfig struct {
	Token string
}

//
// Function
//

type CreateFunctionBuildOptions struct {
	Logger                     logger.Logger
	FunctionConfig             functionconfig.Config
	PlatformName               string
	OnAfterConfigUpdate        func(*functionconfig.Config) error
	OutputImageFile            string
	DependantImagesRegistryURL string
}

type CreateFunctionOptions struct {
	Logger                     logger.Logger
	FunctionConfig             functionconfig.Config
	CreationStateUpdated       chan bool
	InputImageFile             string
	AuthConfig                 *AuthConfig
	DependantImagesRegistryURL string
	PermissionOptions          opaclient.PermissionOptions
	AuthSession                auth.Session
	AutofixConfiguration       bool
}

type UpdateFunctionOptions struct {
	FunctionMeta      *functionconfig.Meta
	FunctionSpec      *functionconfig.Spec
	FunctionStatus    *functionconfig.Status
	AuthConfig        *AuthConfig
	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session
}

type DeleteFunctionOptions struct {
	FunctionConfig    functionconfig.Config
	AuthConfig        *AuthConfig
	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session

	// whether to ignore the validation where functions being provisioned cannot be deleted
	IgnoreFunctionStateValidation bool

	// whether api gateways should be deleted if ones exist
	DeleteApiGateways bool
}

type RedeployFunctionOptions struct {
	FunctionMeta                *functionconfig.Meta
	FunctionSpec                *functionconfig.Spec
	AuthConfig                  *AuthConfig
	DependantImagesRegistryURL  string
	AuthSession                 auth.Session
	PermissionOptions           opaclient.PermissionOptions
	CreationStateUpdatedTimeout time.Duration
	DesiredState                functionconfig.FunctionState
}

// CreateFunctionBuildResult holds information detected/generated as a result of a build process
type CreateFunctionBuildResult struct {
	Image string

	// the function configuration read by the builder either from function.yaml or inline configuration
	UpdatedFunctionConfig functionconfig.Config
}

// CreateFunctionResult holds the results of a deployment
type CreateFunctionResult struct {
	CreateFunctionBuildResult
	FunctionStatus functionconfig.Status
	Port           int
	ContainerID    string
}

// GetFunctionsOptions is the base for all platform get options
type GetFunctionsOptions struct {
	Name              string
	Namespace         string
	Labels            string
	ResourceVersion   string
	AuthConfig        *AuthConfig
	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session

	// Enrich functions with their api gateways
	EnrichWithAPIGateways bool
}

type ProxyLogsSource string

const (
	ProxyLogsSourceES    ProxyLogsSource = "elasticsearch"
	ProxyLogsSourceK8s   ProxyLogsSource = "kubernetes"
	ProxyLogsSourceLocal ProxyLogsSource = "local"
)

type ProxyFunctionLogsOptions struct {
	// filtering options
	TimeFilter   *TimeFilter `json:"timeFilter,omitempty"`
	Substring    string      `json:"substring,omitempty"`
	Regexp       string      `json:"regexp,omitempty"`
	ReplicaNames []string    `json:"replicaNames,omitempty"`
	LogLevels    []string    `json:"logLevels,omitempty"`

	// limit options
	Size        int64              `json:"size,omitempty"`
	SearchAfter []types.FieldValue `json:"searchAfter,omitempty"`
	From        int64              `json:"from,omitempty"`

	Source ProxyLogsSource `json:"source,omitempty"`

	// populated internally
	functionName string
	projectName  string
}

func (p *ProxyFunctionLogsOptions) GetFunctionName() string {
	return p.functionName
}

func (p *ProxyFunctionLogsOptions) GetProjectName() string {
	return p.projectName
}

// projectName is variadic to keep existing single-argument callers (functionName only) source
// compatible; pass a project name as the second argument to populate it, e.g.
// NewProxyFunctionLogsOptions(functionName, projectName).
func NewProxyFunctionLogsOptions(functionName string, projectName ...string) *ProxyFunctionLogsOptions {
	options := &ProxyFunctionLogsOptions{functionName: functionName}
	if len(projectName) > 0 {
		options.projectName = projectName[0]
	}
	return options
}

type TimeFilter struct {
	Since *time.Time `json:"since,omitempty"`
	Until *time.Time `json:"until,omitempty"`

	Sort string `json:"sort,omitempty"` // desc or asc
}

// CreateFunctionInvocationOptions is the base for all platform invoke options
type CreateFunctionInvocationOptions struct {
	Name         string
	Namespace    string
	Path         string
	Method       string
	Body         []byte
	Headers      http.Header
	LogLevelName string
	Timeout      time.Duration
	URL          string

	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session

	// the function instance to invoke
	FunctionInstance Function

	// used from nuctl, to avoid validating the input url, which might be overridden when
	// user provides explicit external ip address
	SkipURLValidation bool

	// skip tls verification when invoking a function
	SkipTLSVerification bool
}

func (c *CreateFunctionInvocationOptions) EnrichFunction(ctx context.Context, p Platform) error {
	functions, err := p.GetFunctions(ctx, &GetFunctionsOptions{
		Name:              c.Name,
		Namespace:         c.Namespace,
		AuthSession:       c.AuthSession,
		PermissionOptions: c.PermissionOptions,
	})

	if err != nil {
		return errors.Wrap(err, "Failed to get functions")
	}

	if len(functions) == 0 {
		return nuclio.NewErrNotFound(fmt.Sprintf("Function not found: %s @ %s",
			c.Name,
			c.Namespace))
	}

	// use the first function found (should always be one, but if there's more just use first)
	c.FunctionInstance = functions[0]

	// make sure to initialize the function (some underlying functions are lazy load)
	if err := c.FunctionInstance.Initialize(ctx, nil); err != nil {
		return errors.Wrap(err, "Failed to initialize function")
	}
	return nil
}

const FunctionInvocationDefaultTimeout = time.Minute

// CreateFunctionInvocationResult holds the result of a single invocation
type CreateFunctionInvocationResult struct {
	Headers    http.Header
	Body       []byte
	StatusCode int
}

//
// Project
//

type ProjectMeta struct {
	Name        string            `json:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`

	// Can be used to determine whether the object is stale (not used today)
	// more details @ https://kubernetes.io/docs/reference/using-api/api-concepts/#resource-versions
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

func (pm ProjectMeta) IsEqual(other ProjectMeta) bool {
	labels := common.GetStringToStringMapOrEmpty(pm.Labels)
	otherLabels := common.GetStringToStringMapOrEmpty(other.Labels)
	annotations := common.GetStringToStringMapOrEmpty(pm.Annotations)
	otherAnnotations := common.GetStringToStringMapOrEmpty(other.Annotations)

	return pm.Name == other.Name &&
		pm.Namespace == other.Namespace &&
		reflect.DeepEqual(labels, otherLabels) &&
		reflect.DeepEqual(annotations, otherAnnotations)
}

type ProjectSpec struct {
	Description                 string            `json:"description,omitempty"`
	Owner                       string            `json:"owner,omitempty"`
	DefaultFunctionNodeSelector map[string]string `json:"defaultFunctionNodeSelector,omitempty"`
}

func (ps ProjectSpec) IsEqual(other ProjectSpec) bool {

	if ps.DefaultFunctionNodeSelector == nil && other.DefaultFunctionNodeSelector != nil ||
		ps.DefaultFunctionNodeSelector != nil && other.DefaultFunctionNodeSelector == nil {
		return false
	}

	for k, v := range other.DefaultFunctionNodeSelector {
		value, ok := ps.DefaultFunctionNodeSelector[k]
		if !ok || value != v {
			return false
		}
	}
	return ps.Description == other.Description && ps.Owner == other.Owner
}

type ProjectStatus struct {
	AdminStatus       string     `json:"adminStatus,omitempty"`
	OperationalStatus string     `json:"operationalStatus,omitempty"`
	UpdatedAt         *time.Time `json:"updatedAt,omitempty"`
}

func (pst ProjectStatus) IsEqual(other ProjectStatus) bool {
	return pst == other
}

type ProjectConfig struct {
	Meta   ProjectMeta   `json:"meta"`
	Spec   ProjectSpec   `json:"spec"`
	Status ProjectStatus `json:"status,omitempty"`
}

func (pc *ProjectConfig) IsEqual(other *ProjectConfig, ignoreStatus bool) bool {
	return pc.Meta.IsEqual(other.Meta) && pc.Spec.IsEqual(other.Spec) && (ignoreStatus || pc.Status.IsEqual(other.Status))
}

func (pc *ProjectConfig) Scrub() {
	pc.Meta.ResourceVersion = ""
}

type CreateProjectOptions struct {
	ProjectConfig                *ProjectConfig
	RequestOrigin                platformconfig.ProjectsLeaderKind
	SessionCookie                *http.Cookie
	PermissionOptions            opaclient.PermissionOptions
	AuthSession                  auth.Session
	ServiceAccountAuthentication bool
	WaitForCreateCompletion      bool

	// SkipLeaderEvaluation, set from the x-mlrun-force-sync header, instructs the external
	// client to skip 2PC leader evaluation (sync-status / op_id validation and current-op-id
	// CAS) and apply the write directly. Only honored on leader-origin requests; ignored
	// for non-leader callers (otherwise the header would bypass leader forwarding entirely).
	// See headers.MLRunForceSync.
	SkipLeaderEvaluation bool
}

type UpdateProjectOptions struct {
	ProjectConfig                ProjectConfig
	RequestOrigin                platformconfig.ProjectsLeaderKind
	SessionCookie                *http.Cookie
	PermissionOptions            opaclient.PermissionOptions
	AuthSession                  auth.Session
	ServiceAccountAuthentication bool

	// SkipLeaderEvaluation, set from the x-mlrun-force-sync header, instructs the external
	// client to skip 2PC leader evaluation (sync-status / op_id validation and current-op-id
	// CAS) and apply the write directly. Only honored on leader-origin requests; ignored
	// for non-leader callers (otherwise the header would bypass leader forwarding entirely).
	// See headers.MLRunForceSync.
	SkipLeaderEvaluation bool
}

type DeleteProjectStrategy string

const (

	// DeleteProjectStrategyCascading - delete sub resources prior to project deletion, leaving no orphans behind
	DeleteProjectStrategyCascading DeleteProjectStrategy = "cascading"

	// DeleteProjectStrategyRestricted - avoid deleting when project contains related resources (e.g.: functions)
	DeleteProjectStrategyRestricted DeleteProjectStrategy = "restricted"

	// DeleteProjectStrategyCheck - check pre-conditions for project deletion. does not perform deletion.
	DeleteProjectStrategyCheck DeleteProjectStrategy = "check"
)

func ResolveProjectDeletionStrategyOrDefault(projectDeletionStrategy string) DeleteProjectStrategy {
	switch strategy := DeleteProjectStrategy(projectDeletionStrategy); strategy {
	case DeleteProjectStrategyCascading, DeleteProjectStrategyRestricted, DeleteProjectStrategyCheck:
		return strategy
	default:

		// default
		return DeleteProjectStrategyRestricted
	}
}

type DeleteProjectOptions struct {
	Meta                         ProjectMeta
	Strategy                     DeleteProjectStrategy
	RequestOrigin                platformconfig.ProjectsLeaderKind
	SessionCookie                *http.Cookie
	PermissionOptions            opaclient.PermissionOptions
	AuthSession                  auth.Session
	ServiceAccountAuthentication bool

	// SkipLeaderEvaluation, set from the x-mlrun-force-sync header, instructs the external
	// client to skip 2PC leader evaluation (sync-status / op_id validation and current-op-id
	// CAS) and apply the write directly. Only honored on leader-origin requests; ignored
	// for non-leader callers (otherwise the header would bypass leader forwarding entirely).
	// See headers.MLRunForceSync.
	SkipLeaderEvaluation bool

	// allowing us to "block" until related resources are removed.
	// used in testings
	WaitForResourcesDeletionCompletion         bool
	WaitForResourcesDeletionCompletionDuration time.Duration
}

type GetProjectsOptions struct {
	Meta                         ProjectMeta
	PermissionOptions            opaclient.PermissionOptions
	RequestOrigin                platformconfig.ProjectsLeaderKind
	SessionCookie                *http.Cookie
	AuthSession                  auth.Session
	ServiceAccountAuthentication bool
}

// PrepareCreateProjectOptions carries the provision (prepare-create) request options.
type PrepareCreateProjectOptions struct {
	ProjectConfig ProjectConfig
	OpID          string
}

// CommitCreateProjectOptions carries the commit-create request options.
type CommitCreateProjectOptions struct {
	Meta ProjectMeta
	OpID string
}

// CommitUpdateProjectOptions carries a common-set update request options.
type CommitUpdateProjectOptions struct {
	ProjectConfig ProjectConfig
	OpID          string
	PrevOpID      string
}

// PrepareDeleteProjectOptions carries the mark-delete request options.
type PrepareDeleteProjectOptions struct {
	Meta     ProjectMeta
	OpID     string
	PrevOpID string
}

// CommitDeleteProjectOptions carries the final-delete request options.
type CommitDeleteProjectOptions struct {
	Meta ProjectMeta
	OpID string
}

// GetProjectStateOptions carries the single-project state read request options.
type GetProjectStateOptions struct {
	Meta ProjectMeta
}

// GetProjectTrustedIssuersOptions carries the trusted issuers list request options.
type GetProjectTrustedIssuersOptions struct {
	Meta              ProjectMeta
	PermissionOptions opaclient.PermissionOptions
}

// ListProjectStatesOptions carries list request options for the follower's project states, for the leader's reconciliation sweep.
type ListProjectStatesOptions struct {
	Namespace    string
	UpdatedAfter *time.Time
	Cursor       string

	// Limit caps the page size; 0 means no limit. Orca's leader-side client only sends the
	// "limit" query param when it wants a bounded page (Limit > 0), so 0 is both the Go zero
	// value and the wire's "unspecified" case, not a request for zero results.
	Limit int
}

// Project2PCState is the (name, op_id, sync_status) triple returned by every mutating
// follower operation and by each entry of the states list.
type Project2PCState struct {
	Name       string
	OpID       string
	SyncStatus string
}

// Project2PCStatesPage is one page of the follower's project states, for the leader's
// reconciliation sweep.
type Project2PCStatesPage struct {
	States     []*Project2PCState
	NextCursor string
}

// DeepCopyInto to appease k8s
func (ps *ProjectSpec) DeepCopyInto(out *ProjectSpec) {

	// TODO: proper deep copy
	*out = *ps
}

func (pst *ProjectStatus) DeepCopyInto(out *ProjectStatus) {

	// TODO: proper deep copy
	*out = *pst
}

//
// FunctionEvent
//

type FunctionEventMeta struct {
	Name        string            `json:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type FunctionEventTriggerKind string

const FunctionEventTriggerKindHTTP = "http"
const DefaultFunctionEventTriggerKind = FunctionEventTriggerKindHTTP

type FunctionEventSpec struct {
	DisplayName string                 `json:"displayName,omitempty"`
	TriggerName string                 `json:"triggerName,omitempty"`
	TriggerKind string                 `json:"triggerKind,omitempty"`
	Body        string                 `json:"body,omitempty"`
	Attributes  map[string]interface{} `json:"attributes,omitempty"`
}

type FunctionEventConfig struct {
	Meta FunctionEventMeta `json:"meta"`
	Spec FunctionEventSpec `json:"spec"`
}

type CreateFunctionEventOptions struct {
	FunctionEventConfig FunctionEventConfig
	PermissionOptions   opaclient.PermissionOptions
	AuthSession         auth.Session
}

type UpdateFunctionEventOptions struct {
	FunctionEventConfig FunctionEventConfig
	PermissionOptions   opaclient.PermissionOptions
	AuthSession         auth.Session
}

type DeleteFunctionEventOptions struct {
	Meta              FunctionEventMeta
	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session
}

type GetFunctionEventsOptions struct {
	Meta              FunctionEventMeta
	FunctionNames     []string
	PermissionOptions opaclient.PermissionOptions
	AuthSession       auth.Session
}

// DeepCopyInto to appease k8s
func (s *FunctionEventSpec) DeepCopyInto(out *FunctionEventSpec) {

	// TODO: proper deep copy
	*out = *s
}

//
// APIGateway
//

type APIGatewayMeta struct {
	Name              string            `json:"name,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp *metav1.Time      `json:"creationTimestamp,omitempty"`
}

func (agc *APIGatewayConfig) PrepareAPIGatewayForExport(noScrub bool) {
	if !noScrub {
		agc.scrubAPIGatewayData()
	}
}

func (agc *APIGatewayConfig) scrubAPIGatewayData() {

	// scrub namespace from api-gateway meta
	agc.Meta.Namespace = ""

	// creation timestamp won't be relevant on export
	agc.Meta.CreationTimestamp = nil

	// empty status
	agc.Status = APIGatewayStatus{}
}

type APIGatewayAuthenticationSpec struct {
	BasicAuth *BasicAuth       `json:"basicAuth,omitempty"`
	DexAuth   *ingress.DexAuth `json:"dexAuth,omitempty"`
}

type BasicAuth struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

type APIGatewayUpstreamKind string

const (
	APIGatewayUpstreamKindNuclioFunction APIGatewayUpstreamKind = "nucliofunction"
)

type NuclioFunctionAPIGatewaySpec struct {
	Name string `json:"name,omitempty"`
}

type APIGatewayUpstreamSpec struct {
	Kind             APIGatewayUpstreamKind        `json:"kind,omitempty"`
	NuclioFunction   *NuclioFunctionAPIGatewaySpec `json:"nucliofunction,omitempty"`
	Port             int                           `json:"port,omitempty"`
	Percentage       int                           `json:"percentage,omitempty"`
	RewriteTarget    string                        `json:"rewriteTarget,omitempty"`
	ExtraAnnotations map[string]string             `json:"extraAnnotations,omitempty"`
	ExtraLabels      map[string]string             `json:"extraLabels,omitempty"`
}

type APIGatewaySpec struct {
	Host               string                        `json:"host,omitempty"`
	Name               string                        `json:"name,omitempty"`
	Description        string                        `json:"description,omitempty"`
	Path               string                        `json:"path,omitempty"`
	AuthenticationMode auth.AuthenticationMode       `json:"authenticationMode,omitempty"`
	Authentication     *APIGatewayAuthenticationSpec `json:"authentication,omitempty"`
	Upstreams          []APIGatewayUpstreamSpec      `json:"upstreams,omitempty"`
}

type APIGatewayConfig struct {
	Meta   APIGatewayMeta   `json:"metadata,omitempty"`
	Spec   APIGatewaySpec   `json:"spec,omitempty"`
	Status APIGatewayStatus `json:"status,omitempty"`
}

func GetAPIGatewayConfigFromInterface(apiGatewayConfigInterface interface{}) *APIGatewayConfig {
	if apiGatewayConfig, ok := apiGatewayConfigInterface.(*APIGatewayConfig); ok {
		return apiGatewayConfig
	}
	return nil
}

// APIGatewayState is state of api gateway
type APIGatewayState string

// Possible api gateway states
const (
	APIGatewayStateNone                   APIGatewayState = ""
	APIGatewayStateReady                  APIGatewayState = "ready"
	APIGatewayStateError                  APIGatewayState = "error"
	APIGatewayStateWaitingForProvisioning APIGatewayState = "waitingForProvisioning"
)

type APIGatewayStatus struct {
	Name        string          `json:"name,omitempty"`
	LastError   string          `json:"last_error,omitempty"`
	Description string          `json:"description,omitempty"`
	State       APIGatewayState `json:"state,omitempty"`
}

type CreateAPIGatewayOptions struct {
	APIGatewayConfig           *APIGatewayConfig
	AuthSession                auth.Session
	PermissionOptions          opaclient.PermissionOptions
	ValidateFunctionsExistence bool
}

type UpdateAPIGatewayOptions struct {
	APIGatewayConfig           *APIGatewayConfig
	AuthSession                auth.Session
	PermissionOptions          opaclient.PermissionOptions
	ValidateFunctionsExistence bool
}

type DeleteAPIGatewayOptions struct {
	Meta              APIGatewayMeta
	AuthSession       auth.Session
	PermissionOptions opaclient.PermissionOptions
}

type GetAPIGatewaysOptions struct {
	Name              string
	Namespace         string
	Labels            string
	FunctionName      string
	AuthSession       auth.Session
	PermissionOptions opaclient.PermissionOptions
}

// DeepCopyInto to appease k8s
func (s *APIGatewaySpec) DeepCopyInto(out *APIGatewaySpec) {

	// TODO: proper deep copy
	*out = *s
}

type GetFunctionReplicaLogsStreamOptions struct {

	// The replica (pod / container) name
	Name string

	// The replica (pod / container) namespace
	Namespace string

	// Whether to log stream of the replica
	Follow bool

	// A relative time in seconds before the current time from which to show logs.
	SinceSeconds *int64

	// Number of lines to show from the end of the logs
	TailLines *int64

	// A specific container name to stream logs from (if not specified, the "nuclio" container in the pod is used)
	// Relevant only for pods with multiple containers
	ContainerName string

	// Permission options for the log stream
	PermissionOptions opaclient.PermissionOptions
}
