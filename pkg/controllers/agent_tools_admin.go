package controllers

import (
	"errors"

	aitools "github.com/VersusControl/versus-incident/pkg/agent/ai/tools"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"

	"github.com/gofiber/fiber/v2"
)

// ToolAvailability is the bounded server-owned card contract. Requirement and
// Health are summaries only; connection details and raw backend errors never
// cross this boundary.
type ToolAvailability struct {
	Group       aitools.Group       `json:"group"`
	Name        string              `json:"name"`
	DisplayName string              `json:"display_name"`
	Description string              `json:"description"`
	DocsURL     string              `json:"docs_url,omitempty"`
	UIPath      string              `json:"ui_path,omitempty"`
	State       aitools.State       `json:"state"`
	Reason      string              `json:"reason"`
	Action      string              `json:"action"`
	ActionLabel string              `json:"action_label"`
	Enabled     bool                `json:"enabled"`
	Requirement aitools.Requirement `json:"requirement"`
	Health      string              `json:"health,omitempty"`
}

// ToolsetAvailability is the child-hiding product card contract.
type ToolsetAvailability struct {
	ID          string                 `json:"id"`
	Section     aitools.CatalogSection `json:"section"`
	DisplayName string                 `json:"display_name"`
	Description string                 `json:"description"`
	IconKey     string                 `json:"icon_key"`
	DocsURL     string                 `json:"docs_url,omitempty"`
	UIPath      string                 `json:"ui_path,omitempty"`
	Visibility  string                 `json:"visibility"`
	State       aitools.State          `json:"state"`
	Reason      string                 `json:"reason"`
	Action      string                 `json:"action"`
	ActionLabel string                 `json:"action_label"`
	Enabled     bool                   `json:"enabled"`
	ChildCount  int                    `json:"child_count"`
	Requirement aitools.Requirement    `json:"requirement"`
	Health      string                 `json:"health,omitempty"`
}

type AgentToolsAdminController struct {
	manager  *aitools.Manager
	snapshot func(tenancy.OrgScope) aitools.Snapshot
}

func NewAgentToolsAdminController(manager *aitools.Manager, snapshot func(tenancy.OrgScope) aitools.Snapshot) *AgentToolsAdminController {
	if snapshot == nil {
		snapshot = func(tenancy.OrgScope) aitools.Snapshot { return aitools.Snapshot{} }
	}
	return &AgentToolsAdminController{manager: manager, snapshot: snapshot}
}

var (
	answerWhichAgent   = refusal{fiber.StatusBadRequest, "invalid_agent", "Choose the chat agent or the analysis agent."}
	answerToolNotFound = refusal{fiber.StatusBadRequest, "tool_not_found", "This tool was not found. Reload the page."}
	answerToolsUnread  = refusal{fiber.StatusServiceUnavailable, "unavailable", "The tool settings could not be read. Try again in a moment."}
	answerToolsUnsaved = refusal{fiber.StatusServiceUnavailable, "not_saved", "The tool settings could not be saved. Try again in a moment."}
	answerToolsNotKept = refusal{fiber.StatusServiceUnavailable, "storage_unsupported", "The storage of this Versus can't keep tool settings. Use Postgres storage to change them."}
	answerToolsChanged = refusal{fiber.StatusConflict, "settings_changed", "Someone else changed the tool settings. Reload the page, then try again."}
)

func (controller *AgentToolsAdminController) Register(router fiber.Router) {
	group := router.Group("/admin/agent/tools", adminGatewayGuard)
	group.Get("", controller.list)
	group.Put("/:agent/:name", controller.put)
	toolsets := router.Group("/admin/agent/toolsets", adminGatewayGuard)
	toolsets.Get("", controller.listToolsets)
	toolsets.Put("/:agent/:toolset", controller.putToolset)
}

func (controller *AgentToolsAdminController) listToolsets(ctx *fiber.Ctx) error {
	agent := aitools.AgentKind(ctx.Query("agent"))
	if agent != aitools.AgentChat && agent != aitools.AgentAnalyze {
		return answerWhichAgent.send(ctx)
	}
	if controller.manager == nil {
		return answerToolsUnread.send(ctx)
	}
	scope := tenancy.NewOrgScope(middleware.OrgFromContext(ctx))
	view, err := controller.manager.LoadToolsets(scope)
	if err != nil {
		return answerToolsUnread.sendFailure(ctx, "read the tool settings", err)
	}
	snapshot := controller.snapshot(scope)
	metadata := aitools.Toolsets()
	result := make([]ToolsetAvailability, 0, len(metadata))
	for _, toolset := range metadata {
		enabled, err := view.Enabled(agent, toolset.ID)
		if err != nil {
			return answerToolsUnread.sendFailure(ctx, "read the tool settings", err)
		}
		resolution := aitools.Resolve(toolset.Requirement, snapshot, enabled)
		if view.NewerPolicy() {
			resolution = aitools.Resolution{State: aitools.StateDisabledByOperator, Reason: "A newer version of Versus saved these settings, so the tools are off here. Update Versus to use them."}
		}
		if toolset.Permission != "" {
			if allowed, explicit := middleware.RequestPermission(ctx, string(toolset.Permission)); !explicit || !allowed {
				resolution = aitools.Resolution{State: aitools.StateNeedsPermission, Reason: "Your role can't view infrastructure. Ask an admin for access."}
			}
		}
		result = append(result, ToolsetAvailability{
			ID: toolset.ID, Section: toolset.Section, DisplayName: toolset.DisplayName, Description: toolset.Description,
			IconKey: toolset.IconKey, DocsURL: toolset.DocsURL, UIPath: toolset.UIPath, Visibility: toolset.Visibility,
			State: resolution.State, Reason: resolution.Reason, Action: resolution.Action, ActionLabel: resolution.ActionLabel,
			Enabled: enabled, ChildCount: len(toolset.ToolNames), Requirement: toolset.Requirement, Health: resolution.Health,
		})
	}
	legacy, err := controller.manager.Load(scope)
	if err != nil {
		return answerToolsUnread.sendFailure(ctx, "read the tool settings", err)
	}
	legacyDisabled := false
	for _, child := range aitools.Catalog() {
		if child.Group != aitools.GroupVersus {
			continue
		}
		enabled, enabledErr := legacy.Enabled(agent, child.Name)
		if enabledErr != nil {
			return answerToolsUnread.sendFailure(ctx, "read the tool settings", enabledErr)
		}
		if !enabled {
			legacyDisabled = true
			break
		}
	}
	if legacyDisabled {
		result = append(result, ToolsetAvailability{ID: "versus-core", Section: aitools.SectionCommon, DisplayName: "Versus core", Description: "Restore disabled Versus self-knowledge tools.", IconKey: "common", DocsURL: "https://docs.versusincident.com/#/agent/tools/overview?id=versus-tools", Visibility: aitools.VisibilityNonDefault, State: aitools.StateDisabledByOperator, Reason: "Some Versus tools were turned off in an earlier version. Turn this on to use them again.", Enabled: false, ChildCount: versusToolCount(), Requirement: aitools.Requirement{Kind: aitools.RequirementNone}})
	}
	return ctx.JSON(result)
}

func versusToolCount() int {
	count := 0
	for _, metadata := range aitools.Catalog() {
		if metadata.Group == aitools.GroupVersus {
			count++
		}
	}
	return count
}

func (controller *AgentToolsAdminController) list(ctx *fiber.Ctx) error {
	agent := aitools.AgentKind(ctx.Query("agent"))
	if agent != aitools.AgentChat && agent != aitools.AgentAnalyze {
		return answerWhichAgent.send(ctx)
	}
	if controller.manager == nil {
		return answerToolsUnread.send(ctx)
	}
	scope := tenancy.NewOrgScope(middleware.OrgFromContext(ctx))
	snapshot := controller.snapshot(scope)
	view, err := controller.manager.Load(scope)
	if err != nil {
		return answerToolsUnread.sendFailure(ctx, "read the tool settings", err)
	}
	result := make([]ToolAvailability, 0, len(aitools.Catalog()))
	for _, metadata := range aitools.Catalog() {
		enabled, err := view.Enabled(agent, metadata.Name)
		if err != nil {
			return answerToolsUnread.sendFailure(ctx, "read the tool settings", err)
		}
		resolution := aitools.Resolve(metadata.Requirement, snapshot, enabled)
		result = append(result, ToolAvailability{
			Group: metadata.Group, Name: metadata.Name, DisplayName: metadata.DisplayName,
			Description: metadata.Description, DocsURL: metadata.DocsURL, UIPath: metadata.UIPath,
			State: resolution.State, Reason: resolution.Reason,
			Action: resolution.Action, ActionLabel: resolution.ActionLabel, Enabled: enabled, Requirement: metadata.Requirement, Health: resolution.Health,
		})
	}
	return ctx.JSON(result)
}

func (controller *AgentToolsAdminController) put(ctx *fiber.Ctx) error {
	agent := aitools.AgentKind(ctx.Params("agent"))
	name := ctx.Params("name")
	target := boundedToolAuditTarget(agent, name)
	deny := func(answer refusal) error {
		middleware.RecordAdminAudit(ctx, middleware.AuditActionAgentToolChanged, target, middleware.AdminAuditDenied)
		return answer.send(ctx)
	}
	if controller.manager == nil {
		return deny(answerToolsUnread)
	}
	var request struct {
		Enabled *bool `json:"enabled"`
	}
	if err := ctx.BodyParser(&request); err != nil || request.Enabled == nil {
		return deny(answerBadBody)
	}
	scope := tenancy.NewOrgScope(middleware.OrgFromContext(ctx))
	if owner := groupedOwner(name); owner != "" {
		return deny(refusal{fiber.StatusConflict, "managed_by_toolset", "This tool is turned on and off together with its group. Change the group instead."})
	}
	if *request.Enabled {
		metadata, ok := aitools.Lookup(name)
		if !ok {
			return deny(answerToolNotFound)
		}
		resolution := aitools.Resolve(metadata.Requirement, controller.snapshot(scope), true)
		if resolution.State != aitools.StateAvailable {
			return deny(refusal{fiber.StatusConflict, string(resolution.State), resolution.Reason})
		}
	}
	changed, err := controller.manager.SetEnabled(scope, agent, name, *request.Enabled)
	if errors.Is(err, aitools.ErrInvalidAgent) || errors.Is(err, aitools.ErrUnknownTool) {
		return deny(answerToolNotFound)
	}
	if errors.Is(err, storage.ErrUnsupported) {
		return deny(answerToolsNotKept)
	}
	if errors.Is(err, aitools.ErrConflict) {
		return deny(answerToolsChanged)
	}
	if err != nil {
		logFailure("save the tool settings", err)
		return deny(answerToolsUnsaved)
	}
	middleware.RecordAdminAudit(ctx, middleware.AuditActionAgentToolChanged, target, middleware.AdminAuditSuccess)
	return ctx.JSON(fiber.Map{"agent": agent, "name": name, "enabled": *request.Enabled, "changed": changed})
}

func (controller *AgentToolsAdminController) putToolset(ctx *fiber.Ctx) error {
	agent := aitools.AgentKind(ctx.Params("agent"))
	id := ctx.Params("toolset")
	target := boundedToolsetAuditTarget(agent, id)
	deny := func(answer refusal) error {
		middleware.RecordAdminAudit(ctx, middleware.AuditActionAgentToolsetChanged, target, middleware.AdminAuditDenied)
		return answer.send(ctx)
	}
	if controller.manager == nil {
		return deny(answerToolsUnread)
	}
	var request struct {
		Enabled *bool `json:"enabled"`
	}
	if err := ctx.BodyParser(&request); err != nil || request.Enabled == nil {
		return deny(answerBadBody)
	}
	toolset, ok := findToolset(id)
	if id == "versus-core" {
		toolset, ok = recoveryToolset(), true
	}
	if !ok || (agent != aitools.AgentChat && agent != aitools.AgentAnalyze) {
		return deny(answerToolNotFound)
	}
	scope := tenancy.NewOrgScope(middleware.OrgFromContext(ctx))
	if *request.Enabled {
		resolution := aitools.Resolve(toolset.Requirement, controller.snapshot(scope), true)
		if resolution.State != aitools.StateAvailable {
			return deny(refusal{fiber.StatusConflict, string(resolution.State), resolution.Reason})
		}
	}
	var changed bool
	var err error
	if id == "versus-core" {
		if !*request.Enabled {
			return deny(refusal{fiber.StatusConflict, "restore_only", "These tools can't be turned off. You can only turn them back on."})
		}
		for _, child := range aitools.Catalog() {
			if child.Group != aitools.GroupVersus {
				continue
			}
			childChanged, childErr := controller.manager.SetEnabled(scope, agent, child.Name, true)
			if childErr != nil {
				err = childErr
				break
			}
			changed = changed || childChanged
		}
	} else {
		changed, err = controller.manager.SetToolsetEnabled(scope, agent, id, *request.Enabled)
	}
	if errors.Is(err, aitools.ErrNewerPolicyVersion) {
		return deny(refusal{fiber.StatusConflict, "newer_version", "A newer version of Versus saved these settings. Update Versus, then try again."})
	}
	if errors.Is(err, storage.ErrUnsupported) {
		return deny(answerToolsNotKept)
	}
	if errors.Is(err, aitools.ErrConflict) {
		return deny(answerToolsChanged)
	}
	if err != nil {
		logFailure("save the tool settings", err)
		return deny(answerToolsUnsaved)
	}
	middleware.RecordAdminAudit(ctx, middleware.AuditActionAgentToolsetChanged, target, middleware.AdminAuditSuccess)
	return ctx.JSON(fiber.Map{"agent": agent, "id": id, "enabled": *request.Enabled, "changed": changed})
}

func findToolset(id string) (aitools.ToolsetMetadata, bool) {
	for _, toolset := range aitools.Toolsets() {
		if toolset.ID == id {
			return toolset, true
		}
	}
	return aitools.ToolsetMetadata{}, false
}

func recoveryToolset() aitools.ToolsetMetadata {
	return aitools.ToolsetMetadata{ID: "versus-core", Section: aitools.SectionCommon, DisplayName: "Versus core", IconKey: "common", Requirement: aitools.Requirement{Kind: aitools.RequirementNone}, Visibility: aitools.VisibilityNonDefault}
}

func groupedOwner(name string) string {
	for _, toolset := range aitools.Toolsets() {
		if toolset.Section == aitools.SectionCommon {
			continue
		}
		for _, child := range toolset.ToolNames {
			if child == name {
				return toolset.ID
			}
		}
	}
	return ""
}

func boundedToolAuditTarget(agent aitools.AgentKind, name string) string {
	if agent != aitools.AgentChat && agent != aitools.AgentAnalyze {
		return "invalid"
	}
	if _, ok := aitools.Lookup(name); !ok {
		return "invalid"
	}
	return "agent=" + string(agent) + " tool=" + name
}

func boundedToolsetAuditTarget(agent aitools.AgentKind, id string) string {
	if agent != aitools.AgentChat && agent != aitools.AgentAnalyze {
		return "invalid"
	}
	if _, ok := findToolset(id); !ok {
		if id != "versus-core" {
			return "invalid"
		}
	}
	return "agent=" + string(agent) + " toolset=" + id
}
