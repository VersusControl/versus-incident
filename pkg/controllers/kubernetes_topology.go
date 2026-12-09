package controllers

import (
	"errors"
	"strconv"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/kubernetes"

	"github.com/gofiber/fiber/v2"
)

// registerTopologyRoutes adds the Topology map routes to the Kubernetes admin
// group, behind the same permission and cluster gates as every other read.
func (controller *KubernetesAdminController) registerTopologyRoutes(group fiber.Router) {
	group.Get("/topology", controller.topology)
	group.Get("/topology/search", controller.topologySearch)
}

var topologyQueryNames = map[string]bool{"cluster": true, "level": true, "namespace": true, "group": true, "ref": true, "hops": true, "kinds": true}

func (controller *KubernetesAdminController) topology(ctx *fiber.Ctx) error {
	if !singleKnownQuery(ctx, topologyQueryNames) {
		return writeKubernetes(ctx, nil, kubernetes.ErrInvalidArguments)
	}
	query := kubernetes.TopologyQuery{
		Level: strings.Clone(ctx.Query("level")), Namespace: strings.Clone(ctx.Query("namespace")),
		Group: strings.Clone(ctx.Query("group")), Ref: strings.Clone(ctx.Query("ref")),
	}
	if raw := ctx.Query("hops"); raw != "" {
		hops, err := strconv.Atoi(raw)
		if err != nil || hops < 1 || hops > kubernetes.TopologyMaxHops {
			return writeKubernetes(ctx, nil, kubernetes.ErrInvalidArguments)
		}
		query.Hops = hops
	}
	if raw := ctx.Query("kinds"); raw != "" {
		for _, kind := range strings.Split(raw, ",") {
			if kind = strings.TrimSpace(kind); kind != "" {
				query.Kinds = append(query.Kinds, strings.Clone(kind))
			}
		}
	}
	value, err := requestKubernetesService(ctx).Topology(ctx.UserContext(), query)
	if errors.Is(err, kubernetes.ErrTopologyResourceGone) {
		return writeTopologyGone(ctx)
	}
	return writeKubernetes(ctx, value, err)
}

func (controller *KubernetesAdminController) topologySearch(ctx *fiber.Ctx) error {
	if !singleKnownQuery(ctx, map[string]bool{"cluster": true, "q": true}) {
		return writeKubernetes(ctx, nil, kubernetes.ErrInvalidArguments)
	}
	value, err := requestKubernetesService(ctx).SearchTopology(ctx.UserContext(), strings.Clone(ctx.Query("q")))
	return writeKubernetes(ctx, value, err)
}

// writeTopologyGone answers a focus resource or app that is no longer in the
// cluster with its own code, so the map can offer the way back to its apps.
func writeTopologyGone(ctx *fiber.Ctx) error {
	return ctx.Status(fiber.StatusNotFound).JSON(fiber.Map{
		"error":     "This resource is no longer in this cluster.",
		"code":      "topology_resource_gone",
		"action":    "Open the namespace's apps, or search for the resource again.",
		"retryable": false,
	})
}

// singleKnownQuery reports whether every query parameter is one of names and
// appears at most once.
func singleKnownQuery(ctx *fiber.Ctx, names map[string]bool) bool {
	valid := true
	seen := map[string]bool{}
	ctx.Context().QueryArgs().VisitAll(func(key, _ []byte) {
		name := string(key)
		if !names[name] || seen[name] {
			valid = false
		}
		seen[name] = true
	})
	return valid
}
