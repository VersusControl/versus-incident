package controllers

import (
	"errors"
	"time"

	"github.com/VersusControl/versus-incident/pkg/services"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/teams"

	"github.com/gofiber/fiber/v2"
)

// TeamsAdminController exposes CRUD for members and teams plus an
// incident-assignment endpoint. Same X-Gateway-Secret guard as the
// other /api/admin/* controllers.
type TeamsAdminController struct {
	store *teams.Store
}

// NewTeamsAdminController returns a controller backed by the given
// teams store. Pass nil to disable the endpoints entirely (every
// request returns 503).
func NewTeamsAdminController(s *teams.Store) *TeamsAdminController {
	return &TeamsAdminController{store: s}
}

// Register mounts the admin routes:
//
//	GET    /api/admin/members              list
//	POST   /api/admin/members              create
//	GET    /api/admin/members/:id          get one
//	PATCH  /api/admin/members/:id          partial update
//	DELETE /api/admin/members/:id          delete (+ scrub team refs)
//
//	GET    /api/admin/teams                list
//	POST   /api/admin/teams                create
//	GET    /api/admin/teams/:id            get one
//	PATCH  /api/admin/teams/:id            partial update
//	DELETE /api/admin/teams/:id            delete
//
//	POST   /api/admin/incidents/:id/assign assign team + members
func (c *TeamsAdminController) Register(router fiber.Router) {
	m := router.Group("/admin/members", adminGatewayGuard, c.requireStore)
	m.Get("/", c.listMembers)
	m.Post("/", c.createMember)
	m.Get("/:id", c.getMember)
	m.Patch("/:id", c.updateMember)
	m.Delete("/:id", c.deleteMember)

	t := router.Group("/admin/teams", adminGatewayGuard, c.requireStore)
	t.Get("/", c.listTeams)
	t.Post("/", c.createTeam)
	t.Get("/:id", c.getTeam)
	t.Patch("/:id", c.updateTeam)
	t.Delete("/:id", c.deleteTeam)

	// Mounted as a sibling of /admin/incidents so the incidents admin
	// controller can stay focused on read-only history.
	router.Post("/admin/incidents/:id/assign", adminGatewayGuard, c.requireStore, c.assignIncident)
}

func (c *TeamsAdminController) requireStore(ctx *fiber.Ctx) error {
	if c.store == nil {
		return refusal{fiber.StatusServiceUnavailable, "teams_unavailable", "Members and teams could not be loaded when Versus started. Check the server log and the storage settings, then restart Versus."}.send(ctx)
	}
	return ctx.Next()
}

// --- members ---------------------------------------------------------------

// memberPayload mirrors teams.Member but uses pointer fields so PATCH
// callers can distinguish "omitted" from "cleared". A non-nil Meta
// pointer replaces the entire MemberMeta struct; a nil Meta leaves it
// alone.
type memberPayload struct {
	Name  string            `json:"name"`
	Alias string            `json:"alias"`
	Meta  *teams.MemberMeta `json:"meta"`
}

func (c *TeamsAdminController) listMembers(ctx *fiber.Ctx) error {
	return ctx.JSON(fiber.Map{"members": c.store.ListMembers()})
}

func (c *TeamsAdminController) createMember(ctx *fiber.Ctx) error {
	var p memberPayload
	if err := ctx.BodyParser(&p); err != nil {
		return answerBadBody.send(ctx)
	}
	in := teams.Member{Name: p.Name, Alias: p.Alias}
	if p.Meta != nil {
		in.Meta = *p.Meta
	}
	m, err := c.store.CreateMember(in)
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.Status(fiber.StatusCreated).JSON(m)
}

func (c *TeamsAdminController) getMember(ctx *fiber.Ctx) error {
	m, err := c.store.GetMember(ctx.Params("id"))
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.JSON(m)
}

func (c *TeamsAdminController) updateMember(ctx *fiber.Ctx) error {
	var p memberPayload
	if err := ctx.BodyParser(&p); err != nil {
		return answerBadBody.send(ctx)
	}
	patch := teams.Member{Name: p.Name, Alias: p.Alias}
	replaceMeta := p.Meta != nil
	if replaceMeta {
		patch.Meta = *p.Meta
	}
	m, err := c.store.UpdateMember(ctx.Params("id"), patch, replaceMeta)
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.JSON(m)
}

func (c *TeamsAdminController) deleteMember(ctx *fiber.Ctx) error {
	if err := c.store.DeleteMember(ctx.Params("id")); err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.SendStatus(fiber.StatusNoContent)
}

// --- teams -----------------------------------------------------------------

// teamPayload uses a pointer slice for MemberIDs so PATCH can tell
// "omitted" from "replace with empty list".
type teamPayload struct {
	Name        string    `json:"name"`
	Alias       string    `json:"alias"`
	Description string    `json:"description"`
	MemberIDs   *[]string `json:"member_ids"`
}

func (c *TeamsAdminController) listTeams(ctx *fiber.Ctx) error {
	return ctx.JSON(fiber.Map{"teams": c.store.ListTeams()})
}

func (c *TeamsAdminController) createTeam(ctx *fiber.Ctx) error {
	var p teamPayload
	if err := ctx.BodyParser(&p); err != nil {
		return answerBadBody.send(ctx)
	}
	in := teams.Team{Name: p.Name, Alias: p.Alias, Description: p.Description}
	if p.MemberIDs != nil {
		in.MemberIDs = *p.MemberIDs
	}
	t, err := c.store.CreateTeam(in)
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.Status(fiber.StatusCreated).JSON(t)
}

func (c *TeamsAdminController) getTeam(ctx *fiber.Ctx) error {
	t, err := c.store.GetTeam(ctx.Params("id"))
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.JSON(t)
}

func (c *TeamsAdminController) updateTeam(ctx *fiber.Ctx) error {
	var p teamPayload
	if err := ctx.BodyParser(&p); err != nil {
		return answerBadBody.send(ctx)
	}
	patch := teams.Team{Name: p.Name, Alias: p.Alias, Description: p.Description}
	replaceMembers := p.MemberIDs != nil
	if replaceMembers {
		patch.MemberIDs = *p.MemberIDs
	}
	t, err := c.store.UpdateTeam(ctx.Params("id"), patch, replaceMembers)
	if err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.JSON(t)
}

func (c *TeamsAdminController) deleteTeam(ctx *fiber.Ctx) error {
	if err := c.store.DeleteTeam(ctx.Params("id")); err != nil {
		return mapStoreErr(ctx, err)
	}
	return ctx.SendStatus(fiber.StatusNoContent)
}

// --- assignment ------------------------------------------------------------

type assignPayload struct {
	// Pointer so the controller can distinguish "field omitted" (leave
	// existing assignment alone) from `"team_id": ""` / `[]` (clear).
	TeamID    *string   `json:"team_id"`
	MemberIDs *[]string `json:"member_ids"`
}

func (c *TeamsAdminController) assignIncident(ctx *fiber.Ctx) error {
	store := services.Storage()
	if store == nil {
		return answerNoStorage.send(ctx)
	}

	var p assignPayload
	if err := ctx.BodyParser(&p); err != nil {
		return answerBadBody.send(ctx)
	}

	// Validate references against the teams store before we mutate the
	// incident record. Empty / nil clears the field.
	if p.TeamID != nil && *p.TeamID != "" && !c.store.TeamExists(*p.TeamID) {
		return refusal{fiber.StatusBadRequest, "team_not_found", "This team was not found. It may have been deleted. Choose another one."}.send(ctx)
	}
	if p.MemberIDs != nil {
		if err := c.store.ValidateMemberIDs(*p.MemberIDs); err != nil {
			return answerMemberNotFound.send(ctx)
		}
	}

	rec, err := store.GetIncident(ctx.Params("id"))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return answerIncidentNotFound.send(ctx)
		}
		return incidentStorageError(ctx, "get incident for assignment", err)
	}

	if p.TeamID != nil {
		rec.AssignedTeamID = *p.TeamID
	}
	if p.MemberIDs != nil {
		// Store nil rather than [] so the JSON omits the field when empty.
		if len(*p.MemberIDs) == 0 {
			rec.AssignedMemberIDs = nil
		} else {
			rec.AssignedMemberIDs = append([]string(nil), (*p.MemberIDs)...)
		}
	}

	save := func() error { return store.SaveIncident(rec) }
	if assigner, ok := store.(storage.IncidentAssigner); ok {
		// Only the assignment: the alert may be on its way at the same time.
		save = func() error { return assigner.AssignIncident(rec.ID, rec.AssignedTeamID, rec.AssignedMemberIDs) }
	}
	if err := save(); err != nil {
		if errors.Is(err, storage.ErrReadOnlyIncident) {
			return answerReadOnlyIncident.send(ctx)
		}
		return incidentStorageError(ctx, "assign incident", err)
	}
	return ctx.JSON(fiber.Map{
		"id":                  rec.ID,
		"assigned_team_id":    rec.AssignedTeamID,
		"assigned_member_ids": rec.AssignedMemberIDs,
		"updated_at":          time.Now().UTC(),
	})
}

// --- helpers ---------------------------------------------------------------

var answerMemberNotFound = refusal{fiber.StatusBadRequest, "member_not_found", "One of the chosen members was not found. It may have been deleted. Reload the page and choose again."}

func mapStoreErr(ctx *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, teams.ErrNotFound):
		return refusal{fiber.StatusNotFound, "not_found", "This member or team was not found. It may have been deleted. Reload the page."}.send(ctx)
	case errors.Is(err, teams.ErrUnknownMember):
		return answerMemberNotFound.send(ctx)
	case errors.Is(err, teams.ErrInvalid):
		return answerNoName.send(ctx)
	default:
		return answerInternal.sendFailure(ctx, "change the members and teams", err)
	}
}
