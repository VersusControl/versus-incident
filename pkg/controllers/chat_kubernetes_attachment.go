package controllers

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/kubernetes"
	"github.com/VersusControl/versus-incident/pkg/middleware"
	"github.com/VersusControl/versus-incident/pkg/tenancy"

	"github.com/gofiber/fiber/v2"
)

type ChatKubernetesServiceResolver func(orgID, clusterID string) *kubernetes.Service

var (
	chatKubernetesResolverMu sync.RWMutex
	chatKubernetesResolver   ChatKubernetesServiceResolver
	chatKubernetesRegistry   *kubernetes.ServiceRegistry
)

func SetChatKubernetesRegistry(registry *kubernetes.ServiceRegistry) {
	chatKubernetesResolverMu.Lock()
	chatKubernetesRegistry = registry
	chatKubernetesResolverMu.Unlock()
}

// SetChatKubernetesServiceResolver installs the scoped service resolver used to validate resource attachments.
func SetChatKubernetesServiceResolver(resolver ChatKubernetesServiceResolver) {
	chatKubernetesResolverMu.Lock()
	chatKubernetesResolver = resolver
	chatKubernetesResolverMu.Unlock()
}

var (
	answerResourceInvalid = refusal{fiber.StatusBadRequest, "invalid_attachment", "This resource could not be attached. Choose it again."}
	answerClusterHidden   = refusal{fiber.StatusNotFound, "cluster_not_found", "This cluster was not found. Choose a cluster you can open."}
)

func validateChatKubernetesAttachment(ctx *fiber.Ctx, attachment *core.ChatAttachment) error {
	if attachment == nil || attachment.Resource == nil {
		return nil
	}
	resource := attachment.Resource
	resource.Break = nil
	if resource.Provider != "kubernetes" || resource.ResourceID == "" || resource.Name == "" {
		return answerResourceInvalid.send(ctx)
	}
	allowed, explicit := middleware.RequestPermission(ctx, string(core.PermissionInfrastructureView))
	if !explicit || !allowed {
		return refusePermission(ctx, core.PermissionInfrastructureView)
	}
	chatKubernetesResolverMu.RLock()
	resolver := chatKubernetesResolver
	registry := chatKubernetesRegistry
	chatKubernetesResolverMu.RUnlock()
	if resolver == nil {
		return refusal{fiber.StatusServiceUnavailable, "connector_not_configured", "No Kubernetes cluster is connected. Add one in connectors.yaml, then restart Versus."}.send(ctx)
	}
	orgID := tenancy.NormalizeOrgID(middleware.OrgFromContext(ctx))
	if registry != nil && registry.Multiple() && resource.Cluster == "" {
		return writeKubernetes(ctx, nil, kubernetes.ErrClusterRequired)
	}
	if resource.Cluster != "" && core.CallerAuthorizationPresent(ctx.UserContext()) && !core.CallerClusterAllowed(ctx.UserContext(), resource.Cluster) {
		return answerClusterHidden.send(ctx)
	}
	service := resolver(orgID, resource.Cluster)
	if service == nil {
		if registry != nil && registry.Multiple() {
			return writeKubernetes(ctx, nil, kubernetes.ErrClusterNotFound)
		}
		return refusal{fiber.StatusForbidden, "cluster_not_available", "You can't open this cluster. Choose another one."}.send(ctx)
	}
	scope := service.Scope()
	if core.CallerAuthorizationPresent(ctx.UserContext()) && !core.CallerClusterAllowed(ctx.UserContext(), scope.ClusterID) {
		return answerClusterHidden.send(ctx)
	}
	if tenancy.NormalizeOrgID(scope.OrgID) != orgID {
		return refusal{fiber.StatusForbidden, "cluster_not_available", "You can't open this cluster. Choose another one."}.send(ctx)
	}
	if resource.Cluster == "" {
		resource.Cluster = scope.ClusterID
	}
	if resource.Cluster != scope.ClusterID {
		return refusal{fiber.StatusForbidden, "cluster_not_available", "You can't open this cluster. Choose another one."}.send(ctx)
	}
	if resource.Namespace != "" && (strings.TrimSpace(resource.Namespace) != resource.Namespace || strings.ContainsAny(resource.Namespace, "/\\\x00\r\n")) || strings.TrimSpace(resource.Name) != resource.Name || strings.ContainsAny(resource.Name, "/\\\x00\r\n") {
		return answerResourceInvalid.send(ctx)
	}
	discovery, err := service.Discover(ctx.UserContext())
	if err != nil {
		return refusal{fiber.StatusBadGateway, "cluster_unreachable", "The cluster did not say which resources it has. Try again in a moment."}.sendFailure(ctx, "list the resource types of a cluster", err)
	}
	var definition *kubernetes.ResourceDefinition
	for index := range discovery.Resources {
		if discovery.Resources[index].ID == resource.ResourceID && discovery.Resources[index].Available {
			definition = &discovery.Resources[index]
			break
		}
	}
	if definition == nil || definition.Namespaced && resource.Namespace == "" || !definition.Namespaced && resource.Namespace != "" {
		return refusal{fiber.StatusBadRequest, "resource_not_readable", "Versus can't read this kind of resource in the cluster. Attach another resource."}.send(ctx)
	}
	if resource.IncludeChanges {
		if resource.UID == "" {
			return answerResourceInvalid.send(ctx)
		}
		issues, err := service.Issues(ctx.UserContext(), kubernetes.IssueOptions{RootUID: resource.UID, Namespace: resource.Namespace, IncludeChanges: true})
		if err != nil {
			return writeKubernetes(ctx, nil, err)
		}
		if len(issues.Items) != 1 || issues.Items[0].Root.Kind != definition.Kind || issues.Items[0].Root.Name != resource.Name || issues.Items[0].Root.Namespace != resource.Namespace {
			return writeKubernetes(ctx, nil, kubernetes.ErrNotFound)
		}
		resource.Break = chatBreakContext(issues.Items[0])
	}
	return nil
}

func chatBreakContext(issue kubernetes.Issue) *core.ChatResourceBreak {
	context := &core.ChatResourceBreak{Rule: issue.Rule, Severity: issue.Severity, BrokeAt: issue.BrokeAt, Count: issue.Count, Of: issue.Of, MoreChanges: issue.MoreChanges, History: issue.History, Rebuilt: append([]string(nil), issue.Rebuilt...), Untracked: append([]string(nil), issue.Untracked...), Partial: issue.Partial, Changes: []core.ChatResourceChange{}}
	context.BrokeAtSource = issue.BrokeAtSource
	for _, linked := range issue.Changes[:min(3, len(issue.Changes))] {
		change := core.ChatResourceChange{Kind: linked.Change.Kind, Namespace: linked.Change.Namespace, Name: linked.Change.Name, Type: string(linked.Change.Type), At: linked.Change.At, Relation: linked.Relation, LeadSeconds: linked.LeadSec}
		for _, field := range linked.Change.Fields {
			change.Fields = append(change.Fields, core.ChatResourceChangeField{Path: field.Path, From: field.From, To: field.To})
		}
		context.Changes = append(context.Changes, change)
	}
	if issue.Evidence != nil {
		context.Evidence = &core.ChatResourceEvidence{Warnings: issue.Evidence.Warnings, Restarts: issue.Evidence.Restarts, Partial: issue.Evidence.Partial, From: issue.Evidence.From, To: issue.Evidence.To}
		for _, item := range issue.Evidence.Terminations {
			context.Evidence.Terminations = append(context.Evidence.Terminations, core.ChatResourceTermination{Reason: item.Reason, ExitCode: item.ExitCode, Signal: item.Signal, ExitHint: item.ExitHint, Count: item.Count, Restarts: item.Restarts, Init: item.Init, Last: item.Last})
		}
		for _, item := range issue.Evidence.Waiting {
			context.Evidence.Waiting = append(context.Evidence.Waiting, core.ChatResourceWaiting{Reason: item.Reason, Count: item.Count, Init: item.Init})
		}
		for _, item := range issue.Evidence.PodReasons {
			context.Evidence.PodReasons = append(context.Evidence.PodReasons, core.ChatResourceReasonCount{Reason: item.Reason, Count: item.Count})
		}
		for _, item := range issue.Evidence.Nodes {
			context.Evidence.Nodes = append(context.Evidence.Nodes, core.ChatResourceReasonCount{Reason: item.Reason, Count: item.Count})
		}
		for _, item := range issue.Evidence.WarningReasons {
			context.Evidence.WarningReasons = append(context.Evidence.WarningReasons, core.ChatResourceReasonCount{Reason: item.Reason, Count: item.Count})
		}
		for _, item := range issue.Evidence.Conditions {
			context.Evidence.Conditions = append(context.Evidence.Conditions, core.ChatResourceConditionReason{Type: item.Type, Reason: item.Reason})
		}
	}
	for {
		encoded, err := json.Marshal(context)
		if err == nil && len(encoded) <= 6<<10 {
			return context
		}
		context.Partial = true
		if evidence := context.Evidence; evidence != nil {
			if len(evidence.WarningReasons) > 1 || len(evidence.WarningReasons) == 1 && evidence.WarningReasons[0].Reason != "Other" {
				evidence.Partial = true
				evidence.WarningReasons = []core.ChatResourceReasonCount{{Reason: "Other", Count: evidence.Warnings}}
				continue
			}
			if len(evidence.Nodes) > 0 {
				evidence.Partial = true
				evidence.Nodes = nil
				continue
			}
		}
		if len(context.Changes) > 0 {
			context.Changes = context.Changes[:len(context.Changes)-1]
			context.MoreChanges++
			continue
		}
		if evidence := context.Evidence; evidence != nil {
			if len(evidence.PodReasons) > 0 {
				evidence.Partial = true
				evidence.PodReasons = evidence.PodReasons[:len(evidence.PodReasons)-1]
				continue
			}
			if len(evidence.Waiting) > 0 {
				evidence.Partial = true
				evidence.Waiting = evidence.Waiting[:len(evidence.Waiting)-1]
				continue
			}
			if len(evidence.Terminations) > 0 {
				evidence.Partial = true
				evidence.Terminations = evidence.Terminations[:len(evidence.Terminations)-1]
				continue
			}
			if len(evidence.Conditions) > 0 {
				evidence.Partial = true
				evidence.Conditions = evidence.Conditions[:len(evidence.Conditions)-1]
				continue
			}
			context.Evidence = nil
			continue
		}
		if len(context.Rebuilt) > 0 {
			context.Rebuilt = context.Rebuilt[:len(context.Rebuilt)-1]
			continue
		}
		if len(context.Untracked) > 0 {
			context.Untracked = context.Untracked[:len(context.Untracked)-1]
			continue
		}
		return context
	}
}
