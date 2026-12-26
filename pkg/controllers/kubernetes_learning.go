package controllers

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/tenancy"

	"github.com/gofiber/fiber/v2"
)

const (
	// learningReadTimeout bounds one read of the learning records, so a stalled
	// store answers a cause class instead of holding the request.
	learningReadTimeout = 10 * time.Second
	// maxLearningQueryValue bounds a name taken from the query: a Kubernetes
	// name is at most 253 characters.
	maxLearningQueryValue = 253
	// maxLearningCursor bounds an opaque findings cursor.
	maxLearningCursor = 512
)

// registerLearningRoutes mounts the read-only learning answers. They are
// registered ahead of the strict Kubernetes chain because they read stored
// learning records, not the cluster: a connector whose credential is failing
// still has a learning status to show, and the status is what says so.
func (controller *KubernetesAdminController) registerLearningRoutes(router fiber.Router) {
	router.Get("/admin/kubernetes/learning/status", adminGatewayGuard, controller.requireLearningView, controller.learningStatus)
	router.Get("/admin/kubernetes/learning/findings", adminGatewayGuard, controller.requireLearningView, controller.learningFindings)
	router.Get("/admin/kubernetes/learning/workloads", adminGatewayGuard, controller.requireLearningView, controller.learningWorkload)
	router.Post("/admin/kubernetes/learning/rebuild", adminGatewayGuard, controller.requireLearningRebuild(rebuildStepPreview), controller.learningRebuildPreview)
	router.Get("/admin/kubernetes/learning/rebuild/:id", adminGatewayGuard, controller.requireLearningRebuild(rebuildStepStatus), controller.learningRebuildStatus)
	router.Post("/admin/kubernetes/learning/rebuild/:id/apply", adminGatewayGuard, controller.requireLearningRebuild(rebuildStepApply), controller.learningRebuildApply)
}

// requireLearningView asks for the same permission as every Kubernetes tab
// read, and refuses a cluster the caller may not see before anything is read.
func (controller *KubernetesAdminController) requireLearningView(ctx *fiber.Ctx) error {
	if !callerCanViewInfrastructure(ctx) {
		return refuseCallerInfrastructureView(ctx)
	}
	for _, key := range []string{"cluster", "state", "cursor", "limit", "namespace", "workload"} {
		if len(ctx.Context().QueryArgs().PeekMulti(key)) > 1 {
			return writeLearningError(ctx, kubernetes.ErrInvalidArguments)
		}
	}
	cluster := ctx.Query("cluster")
	if len(cluster) > maxLearningQueryValue {
		return writeLearningError(ctx, kubernetes.ErrInvalidArguments)
	}
	if cluster != "" && !core.CallerClusterAllowed(ctx.UserContext(), cluster) {
		return writeLearningError(ctx, kubernetes.ErrClusterNotFound)
	}
	return ctx.Next()
}

func (controller *KubernetesAdminController) currentLearningView() kubernetes.LearningView {
	if controller != nil && controller.learning != nil {
		if view := controller.learning(); view != nil {
			return view
		}
	}
	return kubernetes.CurrentLearningView()
}

// learningScope is the request's organization and the clusters the caller may
// see; nil clusters means every cluster.
func learningScope(ctx *fiber.Ctx) kubernetes.LearningScope {
	scope := kubernetes.LearningScope{Org: tenancy.NewOrgScope(middleware.OrgFromContext(ctx))}
	if clusters := core.CallerClusterScope(ctx.UserContext()); clusters != nil {
		scope.Clusters = append([]string{}, clusters.IDs...)
	}
	return scope
}

func (controller *KubernetesAdminController) learningStatus(ctx *fiber.Ctx) error {
	query := kubernetes.LearningStatusQuery{Scope: learningScope(ctx), Cluster: strings.Clone(ctx.Query("cluster"))}
	readCtx, cancel := context.WithTimeout(ctx.UserContext(), learningReadTimeout)
	defer cancel()
	status, err := controller.currentLearningView().Status(readCtx, query)
	if err != nil {
		return writeLearningError(ctx, err)
	}
	// The view is asked for the caller's clusters only; a cluster it returns
	// anyway is dropped rather than shown.
	if status.Clusters != nil {
		visible := make([]kubernetes.LearningCluster, 0, len(status.Clusters))
		for _, cluster := range status.Clusters {
			if query.Scope.Allows(cluster.Cluster) && core.CallerClusterAllowed(ctx.UserContext(), cluster.Cluster) {
				visible = append(visible, cluster)
			}
		}
		status.Clusters = visible
	}
	return ctx.JSON(status)
}

func (controller *KubernetesAdminController) learningFindings(ctx *fiber.Ctx) error {
	limit := kubernetes.LearningFindingsDefaultLimit
	if raw := ctx.Query("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > kubernetes.LearningFindingsMaxLimit {
			return writeLearningError(ctx, kubernetes.ErrInvalidArguments)
		}
		limit = parsed
	}
	state := kubernetes.LearningFindingState(ctx.Query("state"))
	switch state {
	case kubernetes.LearningFindingAny, kubernetes.LearningFindingOpen, kubernetes.LearningFindingEnded:
	default:
		return writeLearningError(ctx, kubernetes.ErrInvalidArguments)
	}
	cursor := ctx.Query("cursor")
	if len(cursor) > maxLearningCursor {
		return writeLearningError(ctx, kubernetes.ErrLearningInvalidCursor)
	}
	query := kubernetes.LearningFindingsQuery{
		Scope:   learningScope(ctx),
		Cluster: strings.Clone(ctx.Query("cluster")),
		State:   kubernetes.LearningFindingState(strings.Clone(string(state))),
		Cursor:  strings.Clone(cursor),
		Limit:   limit,
	}
	readCtx, cancel := context.WithTimeout(ctx.UserContext(), learningReadTimeout)
	defer cancel()
	page, err := controller.currentLearningView().Findings(readCtx, query)
	if err != nil {
		return writeLearningError(ctx, err)
	}
	if page.Items != nil {
		visible := make([]kubernetes.LearningFinding, 0, min(len(page.Items), limit))
		for _, item := range page.Items {
			if len(visible) == limit {
				break
			}
			if query.Scope.Allows(item.Cluster) && core.CallerClusterAllowed(ctx.UserContext(), item.Cluster) {
				visible = append(visible, item)
			}
		}
		page.Items = visible
	}
	return ctx.JSON(page)
}

func (controller *KubernetesAdminController) learningWorkload(ctx *fiber.Ctx) error {
	namespace, workload := ctx.Query("namespace"), ctx.Query("workload")
	if namespace == "" || workload == "" || len(namespace) > maxLearningQueryValue || len(workload) > maxLearningQueryValue {
		return writeLearningError(ctx, kubernetes.ErrInvalidArguments)
	}
	query := kubernetes.LearningWorkloadQuery{
		Scope:     learningScope(ctx),
		Cluster:   strings.Clone(ctx.Query("cluster")),
		Namespace: strings.Clone(namespace),
		Workload:  strings.Clone(workload),
	}
	readCtx, cancel := context.WithTimeout(ctx.UserContext(), learningReadTimeout)
	defer cancel()
	value, err := controller.currentLearningView().Workload(readCtx, query)
	if err != nil {
		return writeLearningError(ctx, err)
	}
	if value.Cluster != "" && (!query.Scope.Allows(value.Cluster) || !core.CallerClusterAllowed(ctx.UserContext(), value.Cluster)) {
		return writeLearningError(ctx, kubernetes.ErrClusterNotFound)
	}
	return ctx.JSON(value)
}

// writeLearningError answers a cause class from a closed vocabulary. The
// error's own text can carry storage or driver detail, so it never reaches
// the body.
func writeLearningError(ctx *fiber.Ctx, err error) error {
	status, code, message := fiber.StatusServiceUnavailable, "unavailable", "Learning is not answering right now. Try again in a moment."
	switch {
	case errors.Is(err, kubernetes.ErrInvalidArguments):
		status, code, message = fiber.StatusBadRequest, "invalid_argument", "This request has a value Versus cannot use. Check the cluster, state and limit."
	case errors.Is(err, kubernetes.ErrLearningInvalidCursor):
		status, code, message = fiber.StatusBadRequest, "invalid_cursor", "This page of findings has expired. Start again from the first page."
	case errors.Is(err, kubernetes.ErrClusterNotFound):
		status, code, message = fiber.StatusNotFound, "cluster_not_found", "This cluster was not found, or you do not have access to it."
	case errors.Is(err, kubernetes.ErrLearningStorageUnavailable):
		code, message = "storage_unavailable", "The Versus database is not answering, so learning cannot be shown. Check the database."
	case errors.Is(err, context.DeadlineExceeded):
		status, code, message = fiber.StatusGatewayTimeout, "timeout", "Reading the learning status took too long. Try again."
	}
	// Per request, so debug: the worker reports a lasting fault itself.
	logging.Debugf("kubernetes learning read failed: code=%s", code)
	return ctx.Status(status).JSON(fiber.Map{"error": message, "code": code})
}
