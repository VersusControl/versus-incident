package controllers

import (
	"errors"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/servicehealth"
	"github.com/VersusControl/versus-incident/pkg/servicetopology"

	"github.com/gofiber/fiber/v2"
)

const auditActionServiceHealthSettingsChanged = "agent.service_health.settings.changed"

// ServiceHealthController serves persisted snapshots, topology, and runtime timing settings.
type ServiceHealthController struct {
	manager  *servicehealth.Manager
	topology *servicetopology.Manager
}

// NewServiceHealthController constructs the always-enabled OSS controller.
func NewServiceHealthController(manager *servicehealth.Manager) *ServiceHealthController {
	return &ServiceHealthController{manager: manager}
}

// NewServiceHealthControllerWithTopology constructs independent health and topology routes.
func NewServiceHealthControllerWithTopology(manager *servicehealth.Manager, topology *servicetopology.Manager) *ServiceHealthController {
	return &ServiceHealthController{manager: manager, topology: topology}
}

// Register mounts the authorized Service Health read and settings routes.
func (controller *ServiceHealthController) Register(router fiber.Router) {
	group := router.Group("/agent", adminGatewayGuard)
	group.Get("/service-health", controller.getServiceHealth)
	group.Get("/service-topology", controller.getServiceTopology)
	group.Get("/service-health/settings", controller.getServiceHealthSettings)
	group.Patch("/service-health/settings", controller.patchServiceHealthSettings)
}

func (controller *ServiceHealthController) getServiceTopology(ctx *fiber.Ctx) error {
	allowed, explicit := middleware.RequestPermission(ctx, string(core.PermissionInfrastructureView))
	if !explicit || !allowed {
		return refusePermission(ctx, core.PermissionInfrastructureView)
	}
	return ctx.JSON(controller.topology.Snapshot(ctx.UserContext(), middleware.OrgFromContext(ctx)))
}

var (
	answerHealthUnread         = refusal{fiber.StatusServiceUnavailable, "unavailable", "The service health could not be read. Try again in a moment."}
	answerHealthSettingsUnread = refusal{fiber.StatusServiceUnavailable, "unavailable", "The service health settings could not be read. Try again in a moment."}
)

func (controller *ServiceHealthController) getServiceHealth(ctx *fiber.Ctx) error {
	if controller.manager == nil {
		return answerHealthUnread.send(ctx)
	}
	snapshot, err := controller.manager.SnapshotFor(ctx.UserContext(), middleware.OrgFromContext(ctx))
	if err != nil {
		return answerHealthUnread.sendFailure(ctx, "read the service health", err)
	}
	return ctx.JSON(snapshot)
}

func (controller *ServiceHealthController) getServiceHealthSettings(ctx *fiber.Ctx) error {
	if controller.manager == nil {
		return answerHealthSettingsUnread.send(ctx)
	}
	settings, err := controller.manager.LoadSettings(middleware.OrgFromContext(ctx))
	if err != nil {
		return answerHealthSettingsUnread.sendFailure(ctx, "read the service health settings", err)
	}
	return ctx.JSON(settings)
}

func (controller *ServiceHealthController) patchServiceHealthSettings(ctx *fiber.Ctx) error {
	deny := func(answer refusal) error {
		middleware.RecordAdminAudit(ctx, auditActionServiceHealthSettingsChanged, "service-health", middleware.AdminAuditDenied)
		return answer.send(ctx)
	}
	if allowed, explicit := middleware.RequestPermission(ctx, string(core.PermissionServiceHealthSettingsWrite)); !explicit || !allowed {
		return deny(refusal{fiber.StatusForbidden, "permission_required", "Your role doesn't allow this. Ask an admin for access."})
	}
	if controller.manager == nil {
		return deny(answerHealthSettingsUnread)
	}
	var request struct {
		IntervalSeconds *int    `json:"interval_seconds"`
		WindowSeconds   *int    `json:"window_seconds"`
		Revision        *uint64 `json:"revision"`
	}
	if err := ctx.BodyParser(&request); err != nil || request.IntervalSeconds == nil || request.WindowSeconds == nil || request.Revision == nil {
		return deny(refusal{fiber.StatusBadRequest, "invalid_settings", "Enter how often to check services and how far to look back, then save again."})
	}
	settings, err := controller.manager.UpdateSettings(middleware.OrgFromContext(ctx), servicehealth.Settings{IntervalSeconds: *request.IntervalSeconds, WindowSeconds: *request.WindowSeconds, Revision: *request.Revision})
	var validation *servicehealth.ValidationError
	switch {
	case errors.As(err, &validation):
		middleware.RecordAdminAudit(ctx, auditActionServiceHealthSettingsChanged, "service-health", middleware.AdminAuditDenied)
		return refusal{fiber.StatusBadRequest, "invalid_settings", "Some values are not valid. Check them, then save again."}.
			sendWith(ctx, fiber.Map{"fields": validation.Fields})
	case errors.Is(err, servicehealth.ErrConflict):
		return deny(refusal{fiber.StatusConflict, "settings_changed", "Someone else changed these settings. Reload the page, then save again."})
	case err != nil:
		logFailure("save the service health settings", err)
		return deny(refusal{fiber.StatusServiceUnavailable, "not_saved", "The service health settings could not be saved. Try again in a moment."})
	}
	middleware.RecordAdminAudit(ctx, auditActionServiceHealthSettingsChanged, "service-health", middleware.AdminAuditSuccess)
	return ctx.JSON(settings)
}
