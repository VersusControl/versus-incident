package estate

import (
	"context"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

// issueTally is one account's open issues, read from one bounded page of
// its queue and counted per place: Topology puts them on groups and
// resources, the Resources list on its rows.
type issueTally struct {
	// capped says the account holds more open issues than the page read:
	// every count is a lower bound.
	capped bool
	// counts are the open issues per owner, and per group node ID when
	// the issue's group is known.
	counts map[string]int
	// tiers count per tier and group node ID: "act:" or "look:" before it.
	tiers map[string]int
	// top is each owner's issue Topology shows first: Act now before
	// Worth a look, else the first in queue order.
	top map[string]issues.Issue
	// severities count each resource's open issues per severity: an
	// EKS insight counts on its cluster, as the issue list's owner filter
	// finds it.
	severities map[string]map[issues.Severity]int
}

// tallyIssues reads at most issueReadLimit open issues of one account in
// region (every Region when empty) and counts them. groupOf places an
// issue that names no group by its owner; nil places it on no group.
func (s *Service) tallyIssues(ctx context.Context, account, region string, groupOf map[string]string) (issueTally, error) {
	out := issueTally{counts: map[string]int{}, tiers: map[string]int{}, top: map[string]issues.Issue{},
		severities: map[string]map[issues.Severity]int{}}
	queue, err := s.issues.Queue(ctx, issues.Filter{Account: account, Region: region}, issueReadLimit+1)
	if err != nil {
		return out, err
	}
	if len(queue) > issueReadLimit {
		queue, out.capped = queue[:issueReadLimit], true
	}
	for _, issue := range queue {
		group := issue.GroupID
		if group == "" {
			group = groupOf[issue.Owner]
		}
		tier := "act:"
		if issue.Tier == issues.TierWorthALook {
			tier = "look:"
		}
		if group != "" {
			out.counts[groupNodeID(issue.Account, group)]++
			out.tiers[tier+groupNodeID(issue.Account, group)]++
		}
		out.counts[issue.Owner]++
		if top, ok := out.top[issue.Owner]; !ok || top.Tier == issues.TierWorthALook && issue.Tier != issues.TierWorthALook {
			out.top[issue.Owner] = issue
		}
		resource := issues.OwnerResource(issue.Owner)
		bySeverity := out.severities[resource]
		if bySeverity == nil {
			bySeverity = map[issues.Severity]int{}
			out.severities[resource] = bySeverity
		}
		bySeverity[issue.Severity]++
	}
	return out, nil
}
