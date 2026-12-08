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

package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nuclio/nuclio/pkg/common"
	"github.com/nuclio/nuclio/pkg/common/headers"
	"github.com/nuclio/nuclio/pkg/dashboard"
	"github.com/nuclio/nuclio/pkg/opa"
	"github.com/nuclio/nuclio/pkg/platform"
	"github.com/nuclio/nuclio/pkg/platform/kube"
	"github.com/nuclio/nuclio/pkg/platformconfig"
	"github.com/nuclio/nuclio/pkg/restful"

	"github.com/google/uuid"
	"github.com/nuclio/errors"
	"github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/opa-client"
)

// projectFollowerResourceName is the second mount point this type serves, for the dedicated
// /api/follower/projects/* surface.
// It is the same NuclioProject CRD with another registration with its own SA-only auth gate and custom routes.
const projectFollowerResourceName = "api/v1/follower/projects"

// projectFollowerStatus carries the request's op_id, nested under "status" per the wire
// contract (confirmed against orca's feature/project-sync HTTPFollowerClient.projectBody,
// which sends op_id as status.op_id, not top-level).
type projectFollowerStatus struct {
	OpID string `json:"op_id"`
}

// projectFollowerRequest is the request body shape shared by prepare-create, commit-create,
// update, prepare-delete and commit-delete; each operation only populates the fields it needs.
// Metadata/Spec reuse platform.ProjectMeta/platform.ProjectSpec: their json tags already match
// the wire contract's metadata.{labels,annotations} and spec.{owner,description}. Name is never
// read from the body — every operation but list-states takes it from the {name} URL segment.
type projectFollowerRequest struct {
	Metadata *platform.ProjectMeta  `json:"metadata,omitempty"`
	Spec     *platform.ProjectSpec  `json:"spec,omitempty"`
	Status   *projectFollowerStatus `json:"status,omitempty"`
	PrevOpID string                 `json:"prev_op_id,omitempty"`
}

type projectResource struct {
	*resource
}

type projectInfo struct {
	Meta *platform.ProjectMeta `json:"metadata,omitempty"`
	Spec *platform.ProjectSpec `json:"spec,omitempty"`
}

type projectImportInfo struct {
	Project        *projectInfo
	Functions      map[string]*functionInfo
	FunctionEvents map[string]*functionEventInfo
	APIGateways    map[string]*apiGatewayInfo
}

type ProjectImportOptions struct {
	projectInfo *projectImportInfo
	authConfig  *platform.AuthConfig
}

func (pr *projectResource) ExtendMiddlewares() error {
	pr.addAuthMiddleware(nil)

	// The follower surface is SA-only (no user token): every request must be the trusted
	// Oris leader identity, with no fallback (unlike the legacy X-Projects-Role header path
	// on api/projects).
	if pr.GetName() == projectFollowerResourceName {
		pr.GetRouter().Use(pr.requireTrustedLeaderOrigin)
	}
	return nil
}

// GetAll returns all projects
func (pr *projectResource) GetAll(request *http.Request) (map[string]restful.Attributes, error) {
	ctx := request.Context()
	response := map[string]restful.Attributes{}

	// get namespace
	namespace := pr.getNamespaceFromRequest(request)
	if namespace == "" {
		return nil, nuclio.NewErrBadRequest("Namespace must exist")
	}

	requestOrigin, sessionCookie := pr.getRequestOriginAndSessionCookie(request)
	projects, err := pr.getPlatform().GetProjects(ctx, &platform.GetProjectsOptions{
		Meta: platform.ProjectMeta{
			Name:      request.Header.Get(headers.ProjectName),
			Namespace: namespace,
		},
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
		AuthSession:   pr.getCtxSession(ctx),
		SessionCookie: sessionCookie,
		RequestOrigin: requestOrigin,
	})

	if err != nil {
		return nil, errors.Wrap(err, "Failed to get projects")
	}

	exportProject := pr.GetURLParamBoolOrDefault(request, restful.ParamExport, false)

	// create a map of attributes keyed by the project id (name)
	for _, project := range projects {
		if exportProject {
			response[project.GetConfig().Meta.Name] = pr.export(request, project)
		} else {
			response[project.GetConfig().Meta.Name] = pr.projectToAttributes(project)
		}
	}

	return response, nil
}

// GetByID returns a specific project by id
func (pr *projectResource) GetByID(request *http.Request, id string) (restful.Attributes, error) {

	// get namespace
	namespace := pr.getNamespaceFromRequest(request)
	if namespace == "" {
		return nil, nuclio.NewErrBadRequest("Namespace must exist")
	}

	project, err := pr.getProjectByName(request, id, namespace)
	if err != nil {
		return nil, err
	}

	exportProject := pr.GetURLParamBoolOrDefault(request, restful.ParamExport, false)
	if exportProject {
		return pr.export(request, project), nil
	}

	return pr.projectToAttributes(project), nil
}

// Create deploys a project
func (pr *projectResource) Create(request *http.Request) (id string, attributes restful.Attributes, responseErr error) {

	// get the authentication configuration for the request
	authConfig, responseErr := pr.getRequestAuthConfig(request)
	if responseErr != nil {
		return
	}

	importProject := pr.GetURLParamBoolOrDefault(request, restful.ParamImport, false)
	if importProject {
		projectImportOptions, responseErr := pr.getProjectImportOptions(request)
		if responseErr != nil {
			return "", nil, responseErr
		}
		projectImportOptions.authConfig = authConfig

		return pr.importProject(request, projectImportOptions)
	}

	projectInfo, responseErr := pr.getProjectInfoFromRequest(request)
	if responseErr != nil {
		return
	}

	return pr.createProject(request, projectInfo)
}

// Update a project
func (pr *projectResource) Update(request *http.Request, id string) (restful.Attributes, error) {
	ctx := context.WithoutCancel(request.Context())

	// get project config and status from body
	projectInfo, err := pr.getProjectInfoFromRequest(request)
	if err != nil {
		pr.Logger.WarnWithCtx(ctx, "Failed to get project config and status from body", "err", err)
		return nil, errors.Wrap(err, "Failed to get project from request")
	}

	// enrich name with id if empty
	if projectInfo.Meta.Name == "" {
		projectInfo.Meta.Name = id
	}

	if id != projectInfo.Meta.Name {
		return nil, nuclio.NewErrBadRequest("Project name is different from request id")
	}

	requestOrigin, sessionCookie := pr.getRequestOriginAndSessionCookie(request)

	if err := pr.getPlatform().UpdateProject(ctx, &platform.UpdateProjectOptions{
		ProjectConfig: platform.ProjectConfig{
			Meta: *projectInfo.Meta,
			Spec: *projectInfo.Spec,
		},
		AuthSession:   pr.getCtxSession(ctx),
		RequestOrigin: requestOrigin,
		SessionCookie: sessionCookie,
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			RaiseForbidden:      true,
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
		SkipLeaderEvaluation: pr.headerValueIsTrue(request, headers.MLRunForceSync),
	}); err != nil {
		if statusCode := common.ResolveErrorStatusCodeOrDefault(err, http.StatusInternalServerError); statusCode > 300 {
			pr.Logger.WarnWithCtx(ctx, "Failed to update project",
				"err", errors.GetErrorStackString(err, 10))
		}
	}

	return nil, nil
}

// GetCustomRoutes returns a list of custom routes for the resource
func (pr *projectResource) GetCustomRoutes() ([]restful.CustomRoute, error) {

	if pr.GetName() == projectFollowerResourceName {
		return []restful.CustomRoute{
			{Pattern: "/{name}/prepare-create", Method: http.MethodPost, RouteFunc: pr.PrepareCreateProject},
			{Pattern: "/{name}/commit-create", Method: http.MethodPost, RouteFunc: pr.CommitCreateProject},
			{Pattern: "/{name}", Method: http.MethodPut, RouteFunc: pr.CommitUpdateProject},
			{Pattern: "/{name}/prepare-delete", Method: http.MethodPost, RouteFunc: pr.PrepareDeleteProject},
			{Pattern: "/{name}", Method: http.MethodDelete, RouteFunc: pr.CommitDeleteProject},
			{Pattern: "/states", Method: http.MethodGet, RouteFunc: pr.ListProjectStates},
			{Pattern: "/states/{name}", Method: http.MethodGet, RouteFunc: pr.GetProjectState},
		}, nil
	}

	// since delete and update by default assume /resource/{id} and we want to get the id/namespace from the body
	// we need to register custom routes
	return []restful.CustomRoute{
		// TODO: Deprecated. remove this custom update route in 1.15.x
		{
			Pattern:   "/",
			Method:    http.MethodPut,
			RouteFunc: pr.updateProject,
		},
		{
			Pattern:   "/",
			Method:    http.MethodDelete,
			RouteFunc: pr.deleteProject,
		},
		{
			Pattern:   "/{name}/trusted-issuers",
			Method:    http.MethodGet,
			RouteFunc: pr.getTrustedIssuers,
		},
	}, nil
}

// PrepareCreateProject provisions a new project CRD (2PC step 1).
func (pr *projectResource) PrepareCreateProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	reqBody, err := pr.readFollowerRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read prepare-create request for project")
	}

	state, err := pr.getPlatform().PrepareCreateProject(request.Context(), &platform.PrepareCreateProjectOptions{
		ProjectConfig: platform.ProjectConfig{
			Meta: platform.ProjectMeta{
				Name:        pr.GetRouterURLParam(request, "name"),
				Namespace:   pr.getNamespaceFromRequest(request),
				Labels:      reqBody.Metadata.Labels,
				Annotations: reqBody.Metadata.Annotations,
			},
			Spec: platform.ProjectSpec{Owner: reqBody.Spec.Owner, Description: reqBody.Spec.Description},
		},
		OpID: reqBody.Status.OpID,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to prepare create project")
	}
	return pr.followerStateResponse(state), nil
}

// CommitCreateProject activates a provisioned project (2PC step 2) to online.
func (pr *projectResource) CommitCreateProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	reqBody, err := pr.readFollowerRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read commit-create request for project")
	}

	state, err := pr.getPlatform().CommitCreateProject(request.Context(), &platform.CommitCreateProjectOptions{
		Meta: platform.ProjectMeta{Name: pr.GetRouterURLParam(request, "name"), Namespace: pr.getNamespaceFromRequest(request)},
		OpID: reqBody.Status.OpID,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to commit create project")
	}
	return pr.followerStateResponse(state), nil
}

// CommitUpdateProject applies a common-set update to an online project.
func (pr *projectResource) CommitUpdateProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	reqBody, err := pr.readFollowerRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read commit-update request for project")
	}

	state, err := pr.getPlatform().CommitUpdateProject(request.Context(), &platform.CommitUpdateProjectOptions{
		ProjectConfig: platform.ProjectConfig{
			Meta: platform.ProjectMeta{
				Name:        pr.GetRouterURLParam(request, "name"),
				Namespace:   pr.getNamespaceFromRequest(request),
				Labels:      reqBody.Metadata.Labels,
				Annotations: reqBody.Metadata.Annotations,
			},
			Spec: platform.ProjectSpec{Owner: reqBody.Spec.Owner, Description: reqBody.Spec.Description},
		},
		OpID:     reqBody.Status.OpID,
		PrevOpID: reqBody.PrevOpID,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to commit update project")
	}
	return pr.followerStateResponse(state), nil
}

// PrepareDeleteProject marks a project deleting (2PC delete step 1).
func (pr *projectResource) PrepareDeleteProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	reqBody, err := pr.readFollowerRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read prepare-delete request for project")
	}

	state, err := pr.getPlatform().PrepareDeleteProject(request.Context(), &platform.PrepareDeleteProjectOptions{
		Meta:     platform.ProjectMeta{Name: pr.GetRouterURLParam(request, "name"), Namespace: pr.getNamespaceFromRequest(request)},
		OpID:     reqBody.Status.OpID,
		PrevOpID: reqBody.PrevOpID,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to prepare delete project")
	}
	return pr.followerStateResponse(state), nil
}

// CommitDeleteProject purges the project CRD (2PC delete step 2).
func (pr *projectResource) CommitDeleteProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	reqBody, err := pr.readFollowerRequest(request)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read commit-delete request for project")
	}

	state, err := pr.getPlatform().CommitDeleteProject(request.Context(), &platform.CommitDeleteProjectOptions{
		Meta: platform.ProjectMeta{Name: pr.GetRouterURLParam(request, "name"), Namespace: pr.getNamespaceFromRequest(request)},
		OpID: reqBody.Status.OpID,
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to commit delete project")
	}
	return pr.followerStateResponse(state), nil
}

// ListProjectStates lists this follower's projects for the leader's reconciliation sweep.
func (pr *projectResource) ListProjectStates(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	limit := pr.GetURLParamInt64OrDefault(request, "limit", 0)
	if limit < 0 {
		limit = 0
	}
	if limit > int64(math.MaxInt) {
		limit = int64(math.MaxInt)
	}

	options := &platform.ListProjectStatesOptions{
		Namespace: pr.getNamespaceFromRequest(request),
		Cursor:    pr.GetURLParamStringOrDefault(request, "cursor", ""),
		Limit:     int(limit),
	}
	if updatedAfter := pr.GetURLParamStringOrDefault(request, "updated_after", ""); updatedAfter != "" {
		parsed, err := time.Parse(time.RFC3339, updatedAfter)
		if err != nil {
			return nil, nuclio.WrapErrBadRequest(errors.Wrap(err, "Failed to parse updated_after"))
		}
		options.UpdatedAfter = &parsed
	}

	page, err := pr.getPlatform().ListProjectStates(request.Context(), options)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to list project states")
	}

	projects := make([]restful.Attributes, len(page.States))
	for i, state := range page.States {
		projects[i] = restful.Attributes{"name": state.Name, "op_id": state.OpID, "sync_status": state.SyncStatus}
	}
	return &restful.CustomRouteFuncResponse{
		ResourceType: "project",
		Single:       true,
		StatusCode:   http.StatusOK,
		Resources: map[string]restful.Attributes{
			"projects": {"projects": projects, "next_cursor": page.NextCursor},
		},
	}, nil
}

// GetProjectState returns this follower's state for a single project, for the leader's
// CAS-witness refresh between reconciliation sweeps.
func (pr *projectResource) GetProjectState(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	state, err := pr.getPlatform().GetProjectState(request.Context(), &platform.GetProjectStateOptions{
		Meta: platform.ProjectMeta{
			Name:      pr.GetRouterURLParam(request, "name"),
			Namespace: pr.getNamespaceFromRequest(request),
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get project state")
	}
	return pr.followerStateResponse(state), nil
}

func (pr *projectResource) readFollowerRequest(request *http.Request) (*projectFollowerRequest, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read body")
	}

	reqBody := projectFollowerRequest{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &reqBody); err != nil {
			return nil, nuclio.WrapErrBadRequest(errors.Wrap(err, "Failed to parse request JSON body"))
		}
	}
	if reqBody.Metadata == nil {
		reqBody.Metadata = &platform.ProjectMeta{}
	}
	if reqBody.Spec == nil {
		reqBody.Spec = &platform.ProjectSpec{}
	}
	if reqBody.Status == nil {
		reqBody.Status = &projectFollowerStatus{}
	}
	return &reqBody, nil
}

func (pr *projectResource) followerStateResponse(state *platform.Project2PCState) *restful.CustomRouteFuncResponse {
	return &restful.CustomRouteFuncResponse{
		ResourceType: "project",
		Single:       true,
		StatusCode:   http.StatusOK,
		Resources: map[string]restful.Attributes{
			state.Name: {"name": state.Name, "op_id": state.OpID, "sync_status": state.SyncStatus},
		},
	}
}

func (pr *projectResource) export(request *http.Request, project platform.Project) restful.Attributes {
	projectMeta := project.GetConfig().Meta
	ctx := request.Context()
	pr.Logger.InfoWithCtx(ctx, "Exporting project", "projectName", projectMeta.Name)

	// scrub namespace from project
	projectMeta.Namespace = ""

	projectAttributes := pr.projectToAttributes(project)
	projectAttributes["metadata"] = projectMeta

	attributes := restful.Attributes{
		"project":        projectAttributes,
		"functions":      map[string]restful.Attributes{},
		"functionEvents": map[string]restful.Attributes{},
		"apiGateways":    map[string]restful.Attributes{},
	}

	// get functions and function events to export
	functionsMap, functionEventsMap := pr.getFunctionsAndFunctionEventsMap(request, project)

	// get api-gateways to export
	apiGatewaysMap := pr.getAPIGatewaysMap(ctx, project)

	attributes["functions"] = functionsMap
	attributes["functionEvents"] = functionEventsMap
	attributes["apiGateways"] = apiGatewaysMap

	return attributes
}

func (pr *projectResource) getAPIGatewaysMap(ctx context.Context, project platform.Project) map[string]restful.Attributes {
	getAPIGatewaysOptions := platform.GetAPIGatewaysOptions{Namespace: project.GetConfig().Meta.Namespace}
	apiGatewaysMap, err := apiGatewayResourceInstance.GetAllByNamespace(ctx, &getAPIGatewaysOptions, true)
	if err != nil {
		pr.Logger.WarnWithCtx(ctx, "Failed to get all api-gateways in the namespace",
			"namespace", project.GetConfig().Meta.Namespace,
			"err", err)
	}

	return apiGatewaysMap
}

func (pr *projectResource) getFunctionsAndFunctionEventsMap(request *http.Request, project platform.Project) (map[string]restful.Attributes,
	map[string]restful.Attributes) {

	ctx := request.Context()
	functionsMap := map[string]restful.Attributes{}
	functionEventsMap := map[string]restful.Attributes{}

	getFunctionsOptions := &platform.GetFunctionsOptions{
		Name:      "",
		Namespace: project.GetConfig().Meta.Namespace,
		Labels: fmt.Sprintf("%s=%s",
			common.NuclioResourceLabelKeyProjectName,
			project.GetConfig().Meta.Name),
		AuthSession: pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
	}

	functions, err := pr.getPlatform().GetFunctions(ctx, getFunctionsOptions)

	if err != nil {
		return functionsMap, functionEventsMap
	}

	namespace := project.GetConfig().Meta.Namespace

	// create a map of attributes keyed by the function id (name)
	for _, function := range functions {
		exportOptions := pr.getExportOptionsFromRequest(request)
		functionsMap[function.GetConfig().Meta.Name] = functionResourceInstance.export(ctx, function, exportOptions)

		functionEvents := functionEventResourceInstance.getFunctionEvents(request, function, namespace)
		for _, functionEvent := range functionEvents {
			functionEventsMap[functionEvent.GetConfig().Meta.Name] =
				functionEventResourceInstance.functionEventToAttributes(functionEvent)
		}
	}

	return functionsMap, functionEventsMap
}

func (pr *projectResource) createProject(request *http.Request, projectInfoInstance *projectInfo) (id string,
	attributes restful.Attributes, responseErr error) {

	ctx := context.WithoutCancel(request.Context())

	// create a project config
	projectConfig := platform.ProjectConfig{
		Meta: *projectInfoInstance.Meta,
		Spec: *projectInfoInstance.Spec,
	}

	// create a project
	newProject, err := platform.NewAbstractProject(pr.Logger, pr.getPlatform(), projectConfig)
	if err != nil {
		return "", nil, nuclio.WrapErrInternalServerError(err)
	}

	requestOrigin, sessionCookie := pr.getRequestOriginAndSessionCookie(request)

	// just deploy. the status is async through polling
	pr.Logger.DebugWithCtx(ctx, "Creating project", "newProject", newProject.GetConfig())
	if err := pr.getPlatform().CreateProject(ctx, &platform.CreateProjectOptions{
		ProjectConfig: newProject.GetConfig(),
		RequestOrigin: requestOrigin,
		SessionCookie: sessionCookie,
		AuthSession:   pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
		SkipLeaderEvaluation: pr.headerValueIsTrue(request, headers.MLRunForceSync),

		// TODO: read from request header
		// if false - return "202" and let client to poll on resource until it becomes ready
		WaitForCreateCompletion: true,
	}); err != nil {
		if strings.Contains(errors.Cause(err).Error(), "already exists") {
			return "", nil, nuclio.WrapErrConflict(err)
		}
		return "", nil, err
	}

	// set attributes
	attributes = pr.projectToAttributes(newProject)
	pr.Logger.DebugWithCtx(ctx, "Successfully created project",
		"id", id,
		"attributes", attributes)
	return
}

// getRequestOriginAndSessionCookie returns the *claimed* request origin from the legacy
// X-Projects-Role header. It is not itself a verification: pkg/platform/abstract/project/external.Client
// verifies the claim against the caller's authenticated session before treating it as leader-origin
// (see ProjectsLeader.TrustsLeaderOrigin), so a spoofed header here is rejected downstream rather than
// trusted here.
func (pr *projectResource) getRequestOriginAndSessionCookie(request *http.Request) (platformconfig.ProjectsLeaderKind, *http.Cookie) {
	requestOrigin := platformconfig.ProjectsLeaderKind(request.Header.Get(headers.ProjectsRole))

	// ignore error here, and just return a nil cookie when no session was passed (relevant only on leader/follower mode)
	sessionCookie, _ := request.Cookie("session")

	return requestOrigin, sessionCookie
}

func (pr *projectResource) importProject(request *http.Request, projectImportOptions *ProjectImportOptions) (
	id string, attributes restful.Attributes, responseErr error) {
	ctx := request.Context()
	project, err := pr.importProjectIfMissing(request, projectImportOptions)
	if err != nil {
		return "", nil, err
	}

	// assign imported project
	projectImportOptions.projectInfo.Project = &projectInfo{
		Meta: &project.GetConfig().Meta,
		Spec: &project.GetConfig().Spec,
	}

	// enrich
	pr.enrichProjectImportInfoImportResources(ctx, projectImportOptions.projectInfo)

	// import
	failedFunctions := pr.importProjectFunctions(request, projectImportOptions.projectInfo, projectImportOptions.authConfig)
	failedFunctionEvents := pr.importProjectFunctionEvents(request, projectImportOptions.projectInfo, failedFunctions)
	failedAPIGateways := pr.importProjectAPIGateways(request, projectImportOptions.projectInfo)

	attributes = restful.Attributes{
		"functionImportResult": restful.Attributes{
			"createdAmount":   len(projectImportOptions.projectInfo.Functions) - len(failedFunctions),
			"failedAmount":    len(failedFunctions),
			"failedFunctions": failedFunctions,
		},
		"functionEventImportResult": restful.Attributes{
			"createdAmount":        len(projectImportOptions.projectInfo.FunctionEvents) - len(failedFunctionEvents),
			"failedAmount":         len(failedFunctionEvents),
			"failedFunctionEvents": failedFunctionEvents,
		},
		"apiGatewayImportResult": restful.Attributes{
			"createdAmount":     len(projectImportOptions.projectInfo.APIGateways) - len(failedAPIGateways),
			"failedAmount":      len(failedAPIGateways),
			"failedAPIGateways": failedAPIGateways,
		},
	}

	return
}

func (pr *projectResource) importProjectIfMissing(request *http.Request, projectImportOptions *ProjectImportOptions) (
	platform.Project, error) {

	ctx := request.Context()

	projectName := projectImportOptions.projectInfo.Project.Meta.Name
	projectNamespace := projectImportOptions.projectInfo.Project.Meta.Namespace
	pr.Logger.InfoWithCtx(ctx, "Importing project",
		"projectNamespace", projectNamespace,
		"projectName", projectName)

	projects, err := pr.getPlatform().GetProjects(ctx, &platform.GetProjectsOptions{
		Meta:        *projectImportOptions.projectInfo.Project.Meta,
		AuthSession: pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			RaiseForbidden:      true,
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get projects")
	}

	// if not exists, create it
	if len(projects) == 0 {
		pr.Logger.DebugWithCtx(ctx, "Project doesn't exist, creating it",
			"projectNamespace", projectNamespace,
			"projectName", projectName)

		// process (enrich/validate) projectInfo instance
		if err := pr.processProjectInfo(projectImportOptions.projectInfo.Project); err != nil {
			return nil, errors.Wrap(err, "Failed to process project info")
		}

		projectConfig := platform.ProjectConfig{
			Meta: *projectImportOptions.projectInfo.Project.Meta,
			Spec: *projectImportOptions.projectInfo.Project.Spec,
		}

		// create a project
		newProject, err := platform.NewAbstractProject(pr.Logger, pr.getPlatform(), projectConfig)
		if err != nil {
			return nil, nuclio.WrapErrInternalServerError(err)
		}

		if err := newProject.CreateAndWait(ctx, &platform.CreateProjectOptions{
			ProjectConfig: newProject.GetConfig(),
			AuthSession:   pr.getCtxSession(ctx),
			PermissionOptions: opaclient.PermissionOptions{
				OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
			},
		}); err != nil {

			// preserve err - it might contain an informative status code (validation failure, etc)
			return nil, err
		}

		// reassign created instance, it holds changes made during project creation
		projectImportOptions.projectInfo.Project.Meta = &newProject.GetConfig().Meta
		projectImportOptions.projectInfo.Project.Spec = &newProject.GetConfig().Spec

		// get imported project
		return pr.getProjectByName(request, newProject.GetConfig().Meta.Name, newProject.GetConfig().Meta.Namespace)
	}
	return projects[0], nil
}

func (pr *projectResource) importProjectFunctions(request *http.Request, projectImportInfoInstance *projectImportInfo,
	authConfig *platform.AuthConfig) []restful.Attributes {

	ctx := request.Context()

	pr.Logger.InfoWithCtx(ctx, "Importing project functions", "project", projectImportInfoInstance.Project.Meta.Name)

	functionCreateChan := make(chan restful.Attributes, len(projectImportInfoInstance.Functions))
	var functionCreateWaitGroup sync.WaitGroup
	functionCreateWaitGroup.Add(len(projectImportInfoInstance.Functions))

	var failedFunctions []restful.Attributes
	for functionName, function := range projectImportInfoInstance.Functions {
		go func(functionName string, function *functionInfo, wg *sync.WaitGroup) {
			function.Meta.Namespace = projectImportInfoInstance.Project.Meta.Namespace
			if function.Meta.Labels == nil {
				function.Meta.Labels = map[string]string{}
			}
			function.Meta.Labels[common.NuclioResourceLabelKeyProjectName] = projectImportInfoInstance.Project.Meta.Name

			if err := pr.importFunction(request, function, authConfig); err != nil {
				pr.Logger.WarnWithCtx(ctx, "Failed importing function upon project import ",
					"functionName", functionName,
					"err", err,
					"projectName", projectImportInfoInstance.Project.Meta.Name)
				functionCreateChan <- restful.Attributes{
					"function": functionName,
					"error":    err.Error(),
				}
			}

			wg.Done()
		}(functionName, function, &functionCreateWaitGroup)
	}

	functionCreateWaitGroup.Wait()
	close(functionCreateChan)

	for creationError := range functionCreateChan {
		if creationError != nil {
			failedFunctions = append(failedFunctions, creationError)
		}
	}

	return failedFunctions
}

func (pr *projectResource) importFunction(request *http.Request, function *functionInfo, authConfig *platform.AuthConfig) error {
	ctx := request.Context()

	pr.Logger.InfoWithCtx(ctx,
		"Importing project function",
		"function", function.Meta.Name,
		"project", function.Meta.Labels[common.NuclioResourceLabelKeyProjectName])
	functions, err := pr.getPlatform().GetFunctions(ctx, &platform.GetFunctionsOptions{
		Name:        function.Meta.Name,
		Namespace:   function.Meta.Namespace,
		AuthSession: pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			RaiseForbidden:      true,
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
	})
	if err != nil {
		return errors.New("Failed to get functions")
	}
	if len(functions) > 0 {
		return errors.New("Function name already exists")
	}

	// validation finished successfully - store and deploy the given function
	return functionResourceInstance.storeAndDeployFunction(request, function, authConfig, false)
}

func (pr *projectResource) importProjectAPIGateways(request *http.Request,
	projectImportInfoInstance *projectImportInfo) []restful.Attributes {
	var failedAPIGateways []restful.Attributes

	if projectImportInfoInstance.APIGateways == nil {
		return nil
	}

	// iterate over all api gateways and try to create each
	for _, apiGateway := range projectImportInfoInstance.APIGateways {

		if err := kube.ValidateAPIGatewaySpec(apiGateway.Spec); err != nil {
			failedAPIGateways = append(failedAPIGateways, restful.Attributes{
				"apiGateway": apiGateway.Spec.Name,
				"error":      err.Error(),
			})

			// when it is invalid continue to the next api gateway
			continue
		}

		// create the api gateway
		_, _, err := apiGatewayResourceInstance.createAPIGateway(request, apiGateway)
		if err != nil {
			failedAPIGateways = append(failedAPIGateways, restful.Attributes{
				"apiGateway": apiGateway.Spec.Name,
				"error":      err.Error(),
			})
		}
	}

	return failedAPIGateways
}

func (pr *projectResource) importProjectFunctionEvents(request *http.Request,
	projectImportInfoInstance *projectImportInfo,
	failedFunctions []restful.Attributes) []restful.Attributes {

	creationErrorContainsFunction := func(functionName string) bool {
		for _, functionCreationError := range failedFunctions {
			if functionCreationError["function"] == functionName {
				return true
			}
		}
		return false
	}

	var failedFunctionEvents []restful.Attributes

	for _, functionEvent := range projectImportInfoInstance.FunctionEvents {
		switch functionName, found := functionEvent.Meta.Labels[common.NuclioResourceLabelKeyFunctionName]; {
		case !found:
			failedFunctionEvents = append(failedFunctionEvents, restful.Attributes{
				"functionEvent": functionEvent.Spec.DisplayName,
				"error":         "Event doesn't belong to any function",
			})
		case creationErrorContainsFunction(functionName):
			failedFunctionEvents = append(failedFunctionEvents, restful.Attributes{
				"functionEvent": functionEvent.Spec.DisplayName,
				"error":         fmt.Sprintf("Event belongs to function that failed import: %s", functionName),
			})
		default:

			// generate new name for events to avoid collisions
			functionEvent.Meta.Name = uuid.New().String()

			_, err := functionEventResourceInstance.storeAndDeployFunctionEvent(request, functionEvent)
			if err != nil {
				failedFunctionEvents = append(failedFunctionEvents, restful.Attributes{
					"functionEvent": functionEvent.Spec.DisplayName,
					"error":         err.Error(),
				})
			}
		}
	}
	return failedFunctionEvents
}

func (pr *projectResource) getProjectByName(request *http.Request, projectName, projectNamespace string) (platform.Project, error) {
	ctx := request.Context()

	requestOrigin, sessionCookie := pr.getRequestOriginAndSessionCookie(request)
	projects, err := pr.getPlatform().GetProjects(ctx, &platform.GetProjectsOptions{
		Meta: platform.ProjectMeta{
			Name:      projectName,
			Namespace: projectNamespace,
		},
		AuthSession: pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			RaiseForbidden:      true,
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
		RequestOrigin: requestOrigin,
		SessionCookie: sessionCookie,
	})

	if err != nil {
		return nil, errors.Wrap(err, "Failed to get projects")
	}

	if len(projects) == 0 {
		return nil, nuclio.NewErrNotFound("Project not found")
	}
	return projects[0], nil
}

func (pr *projectResource) deleteProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	ctx := request.Context()

	// get project config and status from body
	projectInfo, err := pr.getProjectInfoFromRequest(request)
	if err != nil {
		pr.Logger.WarnWithCtx(ctx, "Failed to get project config and status from body", "err", err)

		return &restful.CustomRouteFuncResponse{
			Single:     true,
			StatusCode: http.StatusBadRequest,
		}, err
	}

	projectDeletionStrategy := request.Header.Get(headers.DeleteProjectStrategy)
	requestOrigin, sessionCookie := pr.getRequestOriginAndSessionCookie(request)

	if err := pr.getPlatform().DeleteProject(ctx, &platform.DeleteProjectOptions{
		Meta:          *projectInfo.Meta,
		Strategy:      platform.ResolveProjectDeletionStrategyOrDefault(projectDeletionStrategy),
		RequestOrigin: requestOrigin,
		SessionCookie: sessionCookie,
		AuthSession:   pr.getCtxSession(ctx),
		PermissionOptions: opaclient.PermissionOptions{
			MemberIds:           opa.GetUserAndGroupIdsFromAuthSession(pr.getCtxSession(ctx)),
			RaiseForbidden:      true,
			OverrideHeaderValue: pr.getTrustedProjectsRoleHeader(request),
		},
		SkipLeaderEvaluation: pr.headerValueIsTrue(request, headers.MLRunForceSync),
	}); err != nil {
		return &restful.CustomRouteFuncResponse{
			Single:     true,
			StatusCode: common.ResolveErrorStatusCodeOrDefault(err, http.StatusInternalServerError),
		}, err
	}

	return &restful.CustomRouteFuncResponse{
		ResourceType: "project",
		Single:       true,
		StatusCode:   http.StatusNoContent,
	}, nil
}

// TODO: Deprecated. remove this custom route in 1.15.x
func (pr *projectResource) updateProject(request *http.Request) (*restful.CustomRouteFuncResponse, error) {

	ctx := request.Context()
	pr.Logger.WarnWithCtx(ctx, "Updating api gateways via /api/projects has been deprecated. "+
		"Please use /api/projects/<project-name>")

	// get project id from body
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read body")
	}

	projectInfoInstance := projectInfo{}
	if err := json.Unmarshal(body, &projectInfoInstance); err != nil {
		return nil, errors.Wrap(err, "Failed to parse JSON body")
	}

	projectId := request.Header.Get(headers.ProjectName)
	if projectInfoInstance.Meta != nil && projectInfoInstance.Meta.Name != "" {
		projectId = projectInfoInstance.Meta.Name
	}

	// retrieve request body so next handler can read it
	request.Body.Close() // nolint: errcheck
	request.Body = io.NopCloser(bytes.NewBuffer(body))

	// update project
	_, err = pr.Update(request, projectId)

	return &restful.CustomRouteFuncResponse{
		ResourceType: "project",
		Single:       true,
		StatusCode:   common.ResolveErrorStatusCodeOrDefault(err, http.StatusNoContent),
		Headers: map[string]string{
			"Deprecation": "true",
			"Link":        fmt.Sprintf("</api/projects/%s>; rel=\"alternate\"", projectId),
		},
	}, err
}

func (pr *projectResource) projectToAttributes(project platform.Project) restful.Attributes {
	attributes := restful.Attributes{
		"metadata": project.GetConfig().Meta,
		"spec":     project.GetConfig().Spec,
		"status":   project.GetConfig().Status,
	}

	return attributes
}

func (pr *projectResource) getNamespaceFromRequest(request *http.Request) string {
	return pr.getNamespaceOrDefault(request.Header.Get(headers.ProjectNamespace))
}

func (pr *projectResource) getProjectInfoFromRequest(request *http.Request) (*projectInfo, error) {

	// read body
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to read body")
	}

	projectInfoInstance := projectInfo{}
	if err := json.Unmarshal(body, &projectInfoInstance); err != nil {
		return nil, nuclio.WrapErrBadRequest(errors.Wrap(err, "Failed to parse JSON body"))
	}

	if err := pr.processProjectInfo(&projectInfoInstance); err != nil {
		return nil, errors.Wrap(err, "Failed to process project info")
	}

	return &projectInfoInstance, nil
}

func (pr *projectResource) getProjectImportOptions(request *http.Request) (*ProjectImportOptions, error) {

	// read body
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, nuclio.WrapErrInternalServerError(errors.Wrap(err, "Failed to read body"))
	}

	projectImportInfoInstance := projectImportInfo{}
	if err = json.Unmarshal(body, &projectImportInfoInstance); err != nil {
		return nil, nuclio.WrapErrBadRequest(errors.Wrap(err, "Failed to parse JSON body"))
	}

	if err = pr.processProjectInfo(projectImportInfoInstance.Project); err != nil {
		return nil, nuclio.WrapErrBadRequest(errors.Wrap(err, "Failed to process project info"))
	}

	return &ProjectImportOptions{
		projectInfo: &projectImportInfoInstance,
	}, nil
}

func (pr *projectResource) processProjectInfo(projectInfoInstance *projectInfo) error {

	// ensure meta
	if projectInfoInstance.Meta == nil {
		projectInfoInstance.Meta = &platform.ProjectMeta{}
	}

	// ensure spec
	if projectInfoInstance.Spec == nil {
		projectInfoInstance.Spec = &platform.ProjectSpec{}
	}

	// ensure namespace
	projectInfoInstance.Meta.Namespace = pr.getNamespaceOrDefault(projectInfoInstance.Meta.Namespace)

	// name must exist
	if projectInfoInstance.Meta.Name == "" {
		return nuclio.NewErrBadRequest("Project name must be provided in metadata")
	}

	// namespace must exists (sanity)
	// TODO: is this really possible considering the fact namespace was enriched beforehand?
	if projectInfoInstance.Meta.Namespace == "" {
		return nuclio.NewErrBadRequest("Project namespace must be provided in metadata")
	}

	return nil
}

func (pr *projectResource) enrichProjectImportInfoImportResources(ctx context.Context,
	projectImportInfoInstance *projectImportInfo) {
	projectName := projectImportInfoInstance.Project.Meta.Name
	projectNamespace := projectImportInfoInstance.Project.Meta.Namespace

	pr.Logger.DebugWithCtx(ctx, "Enriching project resources with project name",
		"projectNamespace", projectNamespace,
		"projectName", projectName)

	for _, functionConfig := range projectImportInfoInstance.Functions {
		if functionConfig.Meta.Labels != nil {
			functionConfig.Meta.Labels[common.NuclioResourceLabelKeyProjectName] = projectImportInfoInstance.Project.Meta.Name
		}
	}

	for _, apiGateway := range projectImportInfoInstance.APIGateways {
		if apiGateway.Meta.Labels != nil {
			apiGateway.Meta.Labels[common.NuclioResourceLabelKeyProjectName] = projectImportInfoInstance.Project.Meta.Name
		}
	}

	for _, functionEvent := range projectImportInfoInstance.FunctionEvents {
		if functionEvent.Meta.Labels != nil {
			functionEvent.Meta.Labels[common.NuclioResourceLabelKeyProjectName] = projectImportInfoInstance.Project.Meta.Name
		}
	}
}

func (pr *projectResource) requireTrustedLeaderOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		projectsLeader := pr.getDashboard().GetPlatformConfiguration().ProjectsLeader
		if projectsLeader == nil ||
			projectsLeader.Kind != platformconfig.ProjectsLeaderKindOris ||
			!projectsLeader.TrustsLeaderOrigin(pr.getCtxSession(request.Context())) {
			responseWriter.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(responseWriter, request)
	})
}

func (pr *projectResource) getTrustedIssuers(request *http.Request) (*restful.CustomRouteFuncResponse, error) {
	namespace := pr.getNamespaceFromRequest(request)
	if namespace == "" {
		return nil, nuclio.NewErrBadRequest("Namespace must exist")
	}

	issuers, err := pr.getPlatform().GetProjectTrustedIssuers(request.Context(), &platform.GetProjectTrustedIssuersOptions{
		Meta: platform.ProjectMeta{
			Name:      pr.GetRouterURLParam(request, "name"),
			Namespace: namespace,
		},
		PermissionOptions: pr.newPermissionOptions(request, true),
	})
	if err != nil {
		return nil, errors.Wrap(err, "Failed to get project trusted issuers")
	}

	return &restful.CustomRouteFuncResponse{
		ResourceType: "trustedIssuers",
		Single:       true,
		StatusCode:   http.StatusOK,
		Resources: map[string]restful.Attributes{
			"trustedIssuers": {"issuers": issuers},
		},
	}, nil
}

// register the resource
var projectResourceInstance = &projectResource{
	resource: newResource("api/projects", []restful.ResourceMethod{
		restful.ResourceMethodGetList,
		restful.ResourceMethodGetDetail,
		restful.ResourceMethodCreate,
		restful.ResourceMethodUpdate,
	}),
}

// register the follower resource: same projectResource type and CRD, second mount point
// (see projectFollowerResourceName).
var projectFollowerResourceInstance = &projectResource{
	resource: newResource(projectFollowerResourceName, []restful.ResourceMethod{}),
}

func init() {
	projectResourceInstance.Resource = projectResourceInstance
	projectResourceInstance.Register(dashboard.DashboardResourceRegistrySingleton)

	projectFollowerResourceInstance.Resource = projectFollowerResourceInstance
	projectFollowerResourceInstance.Register(dashboard.DashboardResourceRegistrySingleton)
}
