package controllers

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/runbook"

	"github.com/gofiber/fiber/v2"
)

// maxRunbookUploadBytes bounds a single uploaded runbook file so a
// malicious or accidental large upload cannot exhaust memory.
const maxRunbookUploadBytes = 1 << 20 // 1 MiB

// RunbookAdminController exposes upload/list/get/delete for the runbook
// corpus that backs the find_runbook tool. Same X-Gateway-Secret guard
// as the other /api/agent/* admin controllers. Runbooks are managed by
// uploading `.md` files (multipart) — there is no free-text editor; to
// change a runbook, re-upload a file with the same name.
type RunbookAdminController struct {
	mgr *runbook.Manager
}

// NewRunbookAdminController returns a controller backed by the runbook
// manager. Pass nil to disable the endpoints entirely (every request
// returns 503) — e.g. when storage is unavailable.
func NewRunbookAdminController(mgr *runbook.Manager) *RunbookAdminController {
	return &RunbookAdminController{mgr: mgr}
}

// Register mounts the runbook admin routes:
//
//	GET    /api/agent/runbooks         list (metadata only)
//	POST   /api/agent/runbooks         upload one or more `.md` files (field "files")
//	GET    /api/agent/runbooks/*       get one (full body)
//	DELETE /api/agent/runbooks/*       delete one
//
// The wildcard `*` carries the runbook ID, which may itself contain `/`
// (corpus-relative paths), so a `:id` param would not match nested IDs.
func (c *RunbookAdminController) Register(router fiber.Router) {
	g := router.Group("/agent/runbooks", adminGatewayGuard, c.requireManager)
	g.Get("/", c.list)
	g.Post("/", c.upload)
	g.Get("/*", c.get)
	g.Delete("/*", c.delete)
}

func (c *RunbookAdminController) requireManager(ctx *fiber.Ctx) error {
	if c.mgr == nil {
		return refusal{fiber.StatusServiceUnavailable, "runbooks_unavailable", "Runbooks need the agent and its AI. Turn them on in the Versus configuration, then restart Versus. If they are on, check the server log."}.send(ctx)
	}
	return ctx.Next()
}

// runbookView is the list/metadata shape — it deliberately OMITS the
// large embedding vector and the full body to keep list responses small.
type runbookView struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Services  []string  `json:"services,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	HasVector bool      `json:"has_vector"`
}

// runbookDetail adds the full markdown body for the single-runbook view.
type runbookDetail struct {
	runbookView
	Body string `json:"body"`
}

func toRunbookView(r runbook.Record) runbookView {
	return runbookView{
		ID:        r.ID,
		Title:     r.Title,
		Services:  r.Services,
		Tags:      r.Tags,
		Source:    r.Source,
		UpdatedAt: r.UpdatedAt,
		HasVector: len(r.Vector) > 0,
	}
}

func (c *RunbookAdminController) list(ctx *fiber.Ctx) error {
	recs := c.mgr.List()
	views := make([]runbookView, 0, len(recs))
	for _, r := range recs {
		views = append(views, toRunbookView(r))
	}
	return ctx.JSON(fiber.Map{
		"runbooks":   views,
		"embeddings": c.mgr.HasEmbedder(),
	})
}

func (c *RunbookAdminController) get(ctx *fiber.Ctx) error {
	id := ctx.Params("*")
	rec, err := c.mgr.Get(id)
	if err != nil {
		return mapRunbookErr(ctx, err)
	}
	return ctx.JSON(runbookDetail{runbookView: toRunbookView(rec), Body: rec.Body})
}

func (c *RunbookAdminController) delete(ctx *fiber.Ctx) error {
	id := ctx.Params("*")
	if err := c.mgr.Delete(id); err != nil {
		return mapRunbookErr(ctx, err)
	}
	return ctx.SendStatus(fiber.StatusNoContent)
}

func (c *RunbookAdminController) upload(ctx *fiber.Ctx) error {
	form, err := ctx.MultipartForm()
	if err != nil {
		return refusal{fiber.StatusBadRequest, "invalid_upload", "Versus could not read the upload. Choose the files again."}.send(ctx)
	}
	headers := form.File["files"]
	if len(headers) == 0 {
		return refusal{fiber.StatusBadRequest, "no_files", "Choose at least one file to upload."}.send(ctx)
	}

	files := make([]runbook.UploadFile, 0, len(headers))
	for _, fh := range headers {
		if !strings.EqualFold(filepath.Ext(fh.Filename), ".md") {
			return refusal{fiber.StatusBadRequest, "not_markdown", fmt.Sprintf("%q is not a Markdown file. Choose files with a name that ends in .md.", fh.Filename)}.send(ctx)
		}
		if fh.Size > maxRunbookUploadBytes {
			return runbookTooLarge(fh.Filename).send(ctx)
		}
		f, openErr := fh.Open()
		if openErr != nil {
			return runbookUnreadable(fh.Filename).sendFailure(ctx, "open an uploaded runbook", openErr)
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxRunbookUploadBytes+1))
		_ = f.Close()
		if readErr != nil {
			return runbookUnreadable(fh.Filename).sendFailure(ctx, "read an uploaded runbook", readErr)
		}
		if len(data) > maxRunbookUploadBytes {
			return runbookTooLarge(fh.Filename).send(ctx)
		}
		files = append(files, runbook.UploadFile{Name: fh.Filename, Content: data})
	}

	n, err := c.mgr.Upload(ctx.UserContext(), files)
	if err != nil {
		return refusal{fiber.StatusInternalServerError, "not_saved", "The runbooks could not be saved. Check the AI provider settings and the server log, then upload them again."}.
			sendFailure(ctx, "save the uploaded runbooks", err)
	}
	return ctx.Status(fiber.StatusCreated).JSON(fiber.Map{
		"ingested":   n,
		"embeddings": c.mgr.HasEmbedder(),
	})
}

func runbookTooLarge(name string) refusal {
	return refusal{fiber.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("%q is larger than %d MB. Make it smaller, then upload it again.", name, maxRunbookUploadBytes>>20)}
}

func runbookUnreadable(name string) refusal {
	return refusal{fiber.StatusInternalServerError, "unreadable_file", fmt.Sprintf("%q could not be read. Upload it again.", name)}
}

// mapRunbookErr maps manager errors onto HTTP status codes.
func mapRunbookErr(ctx *fiber.Ctx, err error) error {
	if errors.Is(err, runbook.ErrNotFound) {
		return refusal{fiber.StatusNotFound, "not_found", "This runbook was not found. It may have been deleted. Reload the list of runbooks."}.send(ctx)
	}
	return answerInternal.sendFailure(ctx, "read or delete a runbook", err)
}
