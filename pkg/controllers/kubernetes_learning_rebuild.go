package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/safego"

	"github.com/gofiber/fiber/v2"
)

const (
	// learningRebuildTimeout bounds one call into the rebuilder. Preview and
	// apply only record a request for the owning worker, so a call that takes
	// longer is stuck, and the caller gets a timeout instead of a held request.
	learningRebuildTimeout = 5 * time.Second
	// maxLearningRebuildBody bounds a preview request body; the request has
	// three short fields.
	maxLearningRebuildBody = 4096
	// maxLearningRebuildID bounds a rebuild job ID taken from the path.
	maxLearningRebuildID = 128

	learningRebuildClusterKey = "versus.kubernetes.learning.rebuild.cluster"
)

// Audit actions of a baseline rebuild. The routes only queue work for the
// owning worker, so they record what the user asked for, not the outcome; the
// outcome is recorded by whoever sees the job settle. A refusal of any kind,
// including a caller without the permission or outside the cluster scope, is
// recorded as refused with the denied result. A deadline that expires after
// the rebuilder was called is recorded as timed out, because the request may
// already have been written. Unavailable storage or an unexplained error is
// recorded as failed: nothing refused the user, the step could not run.
const (
	auditLearningRebuildPreviewRequested = "kubernetes.learning.rebuild.preview_requested"
	auditLearningRebuildApplyRequested   = "kubernetes.learning.rebuild.apply_requested"
	auditLearningRebuildRefused          = "kubernetes.learning.rebuild.refused"
	auditLearningRebuildTimedOut         = "kubernetes.learning.rebuild.timed_out"
	auditLearningRebuildFailed           = "kubernetes.learning.rebuild.failed"
)

const (
	rebuildStepPreview = "preview"
	rebuildStepStatus  = "status"
	rebuildStepApply   = "apply"
)

// rebuildNeedsEnterpriseReason is what a build without a rebuilder answers.
const rebuildNeedsEnterpriseReason = "Rebuilding a baseline needs Versus Enterprise."

// rebuildInvalid is a request the server refuses before the rebuilder is
// asked. Its code and message come from a fixed vocabulary and are safe to
// show.
type rebuildInvalid struct {
	code    string
	message string
}

func (e rebuildInvalid) Error() string { return e.message }

var (
	errRebuildInvalidBody = rebuildInvalid{"invalid_argument", "Versus could not read this rebuild request. Choose what to rebuild and, if you want to leave out a period, its start and end."}
	errRebuildLane        = rebuildInvalid{"lane_not_rebuildable", "Choose metrics. It is the one with a history to rebuild from."}
	errRebuildWindowHalf  = rebuildInvalid{"invalid_window", "Give both the start and the end of the period to leave out, or neither."}
	errRebuildWindowTime  = rebuildInvalid{"invalid_window", "Write the start and end of the period to leave out like 2026-01-31T08:00:00Z."}
	errRebuildWindowUTC   = rebuildInvalid{"window_not_utc", "Give the period to leave out in UTC, with a Z at the end of each time."}
	errRebuildWindowOrder = rebuildInvalid{"invalid_window", "The period to leave out must start before it ends."}
	errRebuildWindowAhead = rebuildInvalid{"window_in_future", "The period to leave out must end before now."}
	errRebuildID          = rebuildInvalid{"invalid_argument", "This rebuild ID is not valid. Use the ID the preview returned."}
	errRebuildCluster     = rebuildInvalid{"invalid_argument", "Choose one cluster to rebuild."}
)

// requireLearningRebuild lets through a caller who may read the Kubernetes tab
// and write its settings, for one cluster the caller may see. Every refusal is
// audited, so an attempt without the permission leaves a trail.
func (controller *KubernetesAdminController) requireLearningRebuild(step string) fiber.Handler {
	return func(ctx *fiber.Ctx) error {
		cluster := strings.Clone(ctx.Query("cluster"))
		if !callerCanViewInfrastructure(ctx) {
			auditLearningRebuildRefusal(ctx, step, cluster, "permission_required")
			return refuseCallerInfrastructureView(ctx)
		}
		if allowed, explicit := middleware.RequestPermission(ctx, string(core.PermissionInfrastructureSettingsWrite)); !explicit || !allowed {
			auditLearningRebuildRefusal(ctx, step, cluster, "permission_required")
			return refusePermission(ctx, core.PermissionInfrastructureSettingsWrite)
		}
		if len(ctx.Context().QueryArgs().PeekMulti("cluster")) > 1 || cluster == "" || len(cluster) > maxLearningQueryValue {
			auditLearningRebuildRefusal(ctx, step, cluster, errRebuildCluster.code)
			return writeLearningRebuildError(ctx, errRebuildCluster)
		}
		if !core.CallerClusterAllowed(ctx.UserContext(), cluster) {
			auditLearningRebuildRefusal(ctx, step, cluster, "cluster_not_found")
			return writeLearningRebuildError(ctx, kubernetes.ErrClusterNotFound)
		}
		ctx.Locals(learningRebuildClusterKey, cluster)
		return ctx.Next()
	}
}

func learningRebuildCluster(ctx *fiber.Ctx) string {
	cluster, _ := ctx.Locals(learningRebuildClusterKey).(string)
	return cluster
}

// currentLearningRebuilder is the installed view's rebuilder; false when the
// view has none, as in a build without a learning worker.
func (controller *KubernetesAdminController) currentLearningRebuilder() (kubernetes.LearningRebuilder, bool) {
	rebuilder, ok := controller.currentLearningView().(kubernetes.LearningRebuilder)
	return rebuilder, ok
}

func (controller *KubernetesAdminController) learningRebuildNow() time.Time {
	if controller.now != nil {
		return controller.now()
	}
	return time.Now()
}

func (controller *KubernetesAdminController) learningRebuildPreview(ctx *fiber.Ctx) error {
	cluster := learningRebuildCluster(ctx)
	rebuilder, ok := controller.currentLearningRebuilder()
	if !ok {
		return answerLearningRebuildNeedsEnterprise(ctx, rebuildStepPreview, cluster)
	}
	request, err := decodeLearningRebuildRequest(ctx.Body(), controller.learningRebuildNow())
	if err != nil {
		auditLearningRebuild(ctx, auditLearningRebuildRefused, rebuildStepPreview, cluster, "", request.ExcludeFrom, request.ExcludeTo, "", learningRebuildErrorCode(err), middleware.AdminAuditDenied)
		return writeLearningRebuildError(ctx, err)
	}
	job, err := controller.callLearningRebuilder(ctx.UserContext(), func(callCtx context.Context) (kubernetes.RebuildJob, error) {
		return rebuilder.PreviewRebuild(callCtx, cluster, request)
	})
	return controller.answerLearningRebuild(ctx, rebuildStepPreview, cluster, request.ExcludeFrom, request.ExcludeTo, job, err)
}

func (controller *KubernetesAdminController) learningRebuildStatus(ctx *fiber.Ctx) error {
	cluster := learningRebuildCluster(ctx)
	rebuilder, ok := controller.currentLearningRebuilder()
	if !ok {
		return answerLearningRebuildNeedsEnterprise(ctx, rebuildStepStatus, cluster)
	}
	id, err := learningRebuildID(ctx)
	if err != nil {
		return writeLearningRebuildError(ctx, err)
	}
	job, err := controller.callLearningRebuilder(ctx.UserContext(), func(callCtx context.Context) (kubernetes.RebuildJob, error) {
		return rebuilder.RebuildStatus(callCtx, cluster, id)
	})
	return controller.answerLearningRebuild(ctx, rebuildStepStatus, cluster, nil, nil, job, err)
}

func (controller *KubernetesAdminController) learningRebuildApply(ctx *fiber.Ctx) error {
	cluster := learningRebuildCluster(ctx)
	rebuilder, ok := controller.currentLearningRebuilder()
	if !ok {
		return answerLearningRebuildNeedsEnterprise(ctx, rebuildStepApply, cluster)
	}
	id, err := learningRebuildID(ctx)
	if err == nil {
		err = decodeLearningRebuildApply(ctx.Body())
	}
	if err != nil {
		auditLearningRebuildRefusal(ctx, rebuildStepApply, cluster, learningRebuildErrorCode(err))
		return writeLearningRebuildError(ctx, err)
	}
	actor := strings.Clone(middleware.RequestActor(ctx))
	if actor == "" {
		actor = core.CallerActor(ctx.UserContext())
	}
	job, err := controller.callLearningRebuilder(ctx.UserContext(), func(callCtx context.Context) (kubernetes.RebuildJob, error) {
		return rebuilder.ApplyRebuild(callCtx, cluster, id, actor)
	})
	return controller.answerLearningRebuild(ctx, rebuildStepApply, cluster, nil, nil, job, err)
}

// callLearningRebuilder runs one rebuilder call under the request deadline. The
// call runs on its own goroutine so a rebuilder that ignores its context still
// cannot hold the request past the deadline; the goroutine ends when the call
// returns.
func (controller *KubernetesAdminController) callLearningRebuilder(parent context.Context, call func(context.Context) (kubernetes.RebuildJob, error)) (kubernetes.RebuildJob, error) {
	timeout := controller.rebuildTimeout
	if timeout <= 0 {
		timeout = learningRebuildTimeout
	}
	callCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	type answer struct {
		job kubernetes.RebuildJob
		err error
	}
	done := make(chan answer, 1)
	safego.Go("learning rebuild", func() {
		var job kubernetes.RebuildJob
		err := safego.Call("learning rebuild", func() (err error) {
			job, err = call(callCtx)
			return err
		})
		done <- answer{job: job, err: err}
	})
	select {
	case result := <-done:
		return result.job, result.err
	case <-callCtx.Done():
		return kubernetes.RebuildJob{}, callCtx.Err()
	}
}

// answerLearningRebuild writes the rebuilder's answer and audits the preview
// or apply request; a status read changes nothing, so only its permission
// refusals are audited. A job for another cluster is never shown. Preview and
// apply answer 202 while the work is queued for the owning worker; a refusal
// answers 200 with the job, whose reason is for the user to read.
func (controller *KubernetesAdminController) answerLearningRebuild(ctx *fiber.Ctx, step, cluster string, from, to *time.Time, job kubernetes.RebuildJob, err error) error {
	if err == nil && job.Cluster != cluster {
		err = kubernetes.ErrRebuildNotFound
	}
	if step == rebuildStepStatus {
		if err != nil {
			return writeLearningRebuildError(ctx, err)
		}
		return ctx.JSON(job)
	}
	if from == nil && to == nil {
		from, to = job.ExcludeFrom, job.ExcludeTo
	}
	if errors.Is(err, context.DeadlineExceeded) {
		auditLearningRebuild(ctx, auditLearningRebuildTimedOut, step, cluster, job.ID, from, to, "", learningRebuildErrorCode(err), middleware.AdminAuditFailure)
		return writeLearningRebuildError(ctx, err)
	}
	if err != nil {
		action, result := auditLearningRebuildRefused, middleware.AdminAuditDenied
		if status, _, _ := learningRebuildErrorClass(err); status == fiber.StatusServiceUnavailable {
			action, result = auditLearningRebuildFailed, middleware.AdminAuditFailure
		}
		auditLearningRebuild(ctx, action, step, cluster, job.ID, from, to, "", learningRebuildErrorCode(err), result)
		return writeLearningRebuildError(ctx, err)
	}
	if job.State == kubernetes.RebuildRefused {
		auditLearningRebuild(ctx, auditLearningRebuildRefused, step, cluster, job.ID, from, to, string(job.State), "refused", middleware.AdminAuditDenied)
		return ctx.JSON(job)
	}
	action := auditLearningRebuildPreviewRequested
	if step == rebuildStepApply {
		action = auditLearningRebuildApplyRequested
	}
	auditLearningRebuild(ctx, action, step, cluster, job.ID, from, to, string(job.State), "", middleware.AdminAuditSuccess)
	return ctx.Status(fiber.StatusAccepted).JSON(job)
}

// answerLearningRebuildNeedsEnterprise is the answer of a build without a
// rebuilder, in the same shape as the other learning answers: the state and
// reason, with everything else null.
func answerLearningRebuildNeedsEnterprise(ctx *fiber.Ctx, step, cluster string) error {
	if step != rebuildStepStatus {
		auditLearningRebuildRefusal(ctx, step, cluster, string(kubernetes.RebuildNeedsEnterprise))
	}
	return ctx.JSON(kubernetes.RebuildJob{Cluster: cluster, Lane: kubernetes.RebuildLaneMetrics, State: kubernetes.RebuildNeedsEnterprise, Reason: rebuildNeedsEnterpriseReason})
}

// decodeLearningRebuildRequest reads a preview request strictly: unknown
// fields, trailing data, a lane other than metrics, and an excluded window that
// is half given, not in UTC, empty or reversed, or ends after now are refused.
// The returned request carries whatever window was read, so a refusal can be
// audited with it.
func decodeLearningRebuildRequest(body []byte, now time.Time) (kubernetes.RebuildRequest, error) {
	var wire struct {
		Lane        string  `json:"lane"`
		ExcludeFrom *string `json:"exclude_from"`
		ExcludeTo   *string `json:"exclude_to"`
	}
	if len(body) > maxLearningRebuildBody || decodeStrictJSON(body, &wire) != nil {
		return kubernetes.RebuildRequest{}, errRebuildInvalidBody
	}
	request := kubernetes.RebuildRequest{Lane: strings.Clone(wire.Lane)}
	var err error
	if request.ExcludeFrom, err = parseLearningRebuildTime(wire.ExcludeFrom); err != nil {
		return request, err
	}
	if request.ExcludeTo, err = parseLearningRebuildTime(wire.ExcludeTo); err != nil {
		return request, err
	}
	if request.Lane != kubernetes.RebuildLaneMetrics {
		return request, errRebuildLane
	}
	switch {
	case request.ExcludeFrom == nil && request.ExcludeTo == nil:
		return request, nil
	case request.ExcludeFrom == nil || request.ExcludeTo == nil:
		return request, errRebuildWindowHalf
	case !request.ExcludeFrom.Before(*request.ExcludeTo):
		return request, errRebuildWindowOrder
	case request.ExcludeTo.After(now):
		return request, errRebuildWindowAhead
	}
	return request, nil
}

// parseLearningRebuildTime reads one end of the excluded window. Only a UTC
// time written with Z is accepted, so a local time sent by mistake is refused
// rather than read as a different hour.
func parseLearningRebuildTime(raw *string) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, *raw)
	if err != nil {
		return nil, errRebuildWindowTime
	}
	if !strings.HasSuffix(*raw, "Z") {
		return nil, errRebuildWindowUTC
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

// decodeLearningRebuildApply accepts an empty body or an empty JSON object.
func decodeLearningRebuildApply(body []byte) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var empty struct{}
	if len(body) > maxLearningRebuildBody || decodeStrictJSON(body, &empty) != nil {
		return errRebuildInvalidBody
	}
	return nil
}

func decodeStrictJSON(body []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// learningRebuildID reads the job ID from the path: a bounded run of plain
// identifier characters.
func learningRebuildID(ctx *fiber.Ctx) (string, error) {
	id := ctx.Params("id")
	if id == "" || len(id) > maxLearningRebuildID {
		return "", errRebuildID
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return "", errRebuildID
		}
	}
	return strings.Clone(id), nil
}

// learningRebuildErrorClass maps an error to the answer a client gets, from a
// closed vocabulary. The error's own text can carry storage or driver detail,
// so it never reaches the body unless it is a request refusal.
func learningRebuildErrorClass(err error) (int, string, string) {
	var invalid rebuildInvalid
	switch {
	case errors.As(err, &invalid):
		return fiber.StatusBadRequest, invalid.code, invalid.message
	case errors.Is(err, kubernetes.ErrInvalidArguments):
		return fiber.StatusBadRequest, "invalid_argument", "This rebuild request has a value Versus cannot use."
	case errors.Is(err, kubernetes.ErrClusterNotFound):
		return fiber.StatusNotFound, "cluster_not_found", "This cluster was not found, or you do not have access to it."
	case errors.Is(err, kubernetes.ErrRebuildNotFound):
		return fiber.StatusNotFound, "rebuild_not_found", "This rebuild was not found. Run a new preview."
	case errors.Is(err, kubernetes.ErrRebuildRunning):
		return fiber.StatusConflict, "rebuild_running", "A rebuild is already running for this cluster. Wait for it to finish."
	case errors.Is(err, kubernetes.ErrRebuildPreviewExpired):
		return fiber.StatusGone, "preview_expired", "The preview is too old to apply. Run a new preview."
	case errors.Is(err, kubernetes.ErrLearningStorageUnavailable):
		return fiber.StatusServiceUnavailable, "storage_unavailable", "The Versus database is not answering, so the rebuild cannot run. Check the database."
	case errors.Is(err, context.DeadlineExceeded):
		return fiber.StatusGatewayTimeout, "timeout", "The learning worker took too long to answer. Try again."
	}
	return fiber.StatusServiceUnavailable, "unavailable", "Rebuilding is not answering right now. Try again in a moment."
}

func learningRebuildErrorCode(err error) string {
	_, code, _ := learningRebuildErrorClass(err)
	return code
}

func writeLearningRebuildError(ctx *fiber.Ctx, err error) error {
	status, code, message := learningRebuildErrorClass(err)
	// Per request, so debug: the worker reports a lasting fault itself.
	logging.Debugf("kubernetes learning rebuild refused: code=%s", code)
	return ctx.Status(status).JSON(fiber.Map{"error": message, "code": code})
}

func auditLearningRebuildRefusal(ctx *fiber.Ctx, step, cluster, code string) {
	auditLearningRebuild(ctx, auditLearningRebuildRefused, step, cluster, "", nil, nil, "", code, middleware.AdminAuditDenied)
}

// auditLearningRebuild records one rebuild step. The hook derives the actor
// from the request; the target names the cluster, the step, the excluded
// window and the outcome. Every value in it is bounded and made of plain
// identifier characters or RFC 3339 times, so it cannot break the layout.
func auditLearningRebuild(ctx *fiber.Ctx, action, step, cluster, id string, from, to *time.Time, state, code, result string) {
	safeCluster := auditSafeClusterID(cluster)
	if safeCluster == "" {
		safeCluster = unresolvedSettingsAuditCluster
	}
	window := "none"
	if from != nil || to != nil {
		window = learningRebuildAuditTime(from) + "/" + learningRebuildAuditTime(to)
	}
	target := "kubernetes:cluster:" + safeCluster + ";lane=" + kubernetes.RebuildLaneMetrics + ";step=" + step + ";window=" + window
	if id != "" {
		target += ";id=" + auditSafeClusterID(id)
	}
	if state != "" {
		target += ";state=" + auditSafeClusterID(state)
	}
	if code != "" {
		target += ";code=" + code
	}
	if len(target) > maxSettingsAuditTarget {
		target = target[:maxSettingsAuditTarget]
	}
	middleware.RecordAdminAudit(ctx, action, target, result)
}

func learningRebuildAuditTime(value *time.Time) string {
	if value == nil {
		return "unset"
	}
	return value.UTC().Format(time.RFC3339)
}
