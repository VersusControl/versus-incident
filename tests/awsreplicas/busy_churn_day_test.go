package awsreplicas

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// pendingCheck is something the store must show by a deadline.
type pendingCheck struct {
	what     string
	at, due  time.Time
	check    func() (bool, string)
	done     bool
	ok       bool
	detail   string
	residual bool
}

// TestAWSBusyAccountChurnDay collects one busy account's Region in
// compressed time for a day, on the shipped cadences and the 20,000-call
// daily target as the server wires them, into Postgres. The account's
// nodes churn at about 1,000 writes an hour (network interfaces created,
// deleted and given addresses, instant fleets naming their instances, one
// request fleet an hour naming none, terminations, the SSM agent's
// check-ins, KMS grants, tags), and AWS_BUSY_UNHEALTHY of
// AWS_BUSY_TARGET_GROUPS target groups are unhealthy all day.
//
// Every security-rule change (a group's ingress, an interface's groups)
// is stored by the next poll; a subnet moved onto a route table with an
// internet gateway is flagged by the exposure rule on the next poll, and a
// group opened to the internet on a public interface too; late events (up
// to 35 minutes) are stored once; every delivered event that is not
// routine is stored exactly once. The projected day the cost answer gives
// (plans[]) stays at or under the target at {4,2,1,1} or milder, agrees
// with the scheduler, and is compared with the calls the day measured.
func TestAWSBusyAccountChurnDay(t *testing.T) {
	dsn, out := busyDir(t, "busy-churn-day")
	groups, unhealthy := envInt("AWS_BUSY_TARGET_GROUPS", 30), envInt("AWS_BUSY_UNHEALTHY", 7)
	settle, measure := time.Duration(envInt("AWS_BUSY_SETTLE_HOURS", 2))*time.Hour, 24*time.Hour
	var extraRegions []string
	if value := os.Getenv("AWS_BUSY_EXTRA_REGIONS"); value != "" {
		extraRegions = strings.Split(value, ",")
	}
	if hours := envInt("AWS_BUSY_HOURS", 24); hours < 24 {
		measure = time.Duration(hours) * time.Hour
	}
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour)}
	start := clock.Now()
	fake.SetClock(clock.Now)
	bad := make([]int, 0, unhealthy)
	for index := range unhealthy {
		bad = append(bad, index*groups/unhealthy)
	}
	fake.SetTargetGroups(groups, bad...)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)

	// The estate: node instances with one interface each in the private
	// subnet; an exposed interface (a public address, SSH open) in the
	// private subnet that routes out by NAT only; a public interface on
	// the public group in the public subnet; one long-lived interface per
	// service group.
	const exposed, public = "eni-0b05e0000000e0001", "eni-0b05e0000000e0002"
	nodeSeq, eniSeq := 0, 0
	var nodes []string
	churned := []string{}
	newNode := func(n *busyNet) (string, string) {
		nodeSeq++
		eniSeq++
		instance, eni := fmt.Sprintf("i-0b05e00000%07d", nodeSeq), fmt.Sprintf("eni-0b05e000%09d", eniSeq)
		n.interfaces[eni] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}, instance: instance}
		nodes = append(nodes, instance)
		return instance, eni
	}
	late := busyServiceGroup(9)
	net.mutate(func(n *busyNet) {
		for range 40 {
			newNode(n)
		}
		n.interfaces[exposed] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyAdminGroup}, public: true}
		n.interfaces[public] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyPublicGroup}, public: true}
		for index := range 5 {
			n.interfaces[fmt.Sprintf("eni-0b05e0000000a%04d", index)] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyServiceGroup(index)}}
		}
		n.groups[late] = map[int]bool{}
	})
	r := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true)
	r.target.Regions = append(r.target.Regions, extraRegions...)
	scope := tenancy.DefaultOrgScope()

	var problems []string
	var checks []*pendingCheck
	expect := func(what string, wait time.Duration, residual bool, check func() (bool, string)) {
		now := clock.Now()
		checks = append(checks, &pendingCheck{what: what, at: now, due: now.Add(wait), check: check, residual: residual})
	}
	routine := map[string]bool{}
	delivered := map[string]time.Time{}
	send := func(event busyEvent) string {
		id := net.deliver(event)
		if event.source == "ssm.amazonaws.com" && event.name == "UpdateInstanceInformation" {
			routine[id] = true
		} else {
			delivered[id] = clock.Now()
		}
		return id
	}
	ec2Event := func(name string, request, response map[string]any) busyEvent {
		return busyEvent{name: name, source: "ec2.amazonaws.com", request: request, response: response, userAgent: "aws-sdk-go-v2 karpenter"}
	}

	// churn is one minute of the nodes' own writes.
	minute := 0
	churn := func() {
		minute++
		for range 5 {
			var eni string
			net.mutate(func(n *busyNet) {
				eniSeq++
				eni = fmt.Sprintf("eni-0b05e000%09d", eniSeq)
				n.interfaces[eni] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}}
			})
			churned = append(churned, eni)
			send(ec2Event("CreateNetworkInterface", map[string]any{"subnetId": busyPrivateSubnet,
				"groupSet": map[string]any{"items": []any{map[string]any{"groupId": busyNodeGroup}}}},
				map[string]any{"networkInterface": map[string]any{"networkInterfaceId": eni}}))
		}
		for range 5 {
			if len(churned) == 0 {
				break
			}
			eni := churned[0]
			churned = churned[1:]
			net.mutate(func(n *busyNet) { delete(n.interfaces, eni) })
			send(ec2Event("DeleteNetworkInterface", map[string]any{"networkInterfaceId": eni}, nil))
		}
		for index := range 4 {
			send(busyEvent{name: "UpdateInstanceInformation", source: "ssm.amazonaws.com", userAgent: "amazon-ssm-agent",
				request: map[string]any{"instanceId": nodes[(minute*4+index)%len(nodes)], "agentStatus": "Active"}})
		}
		if len(churned) > 0 {
			send(ec2Event("AssignPrivateIpAddresses", map[string]any{"networkInterfaceId": churned[len(churned)-1], "secondaryPrivateIpAddressCount": 1}, nil))
		}
		key := "arn:aws:kms:" + region + ":" + account + ":key/0b05e000-0000-4000-8000-000000000001"
		send(busyEvent{name: "CreateGrant", source: "kms.amazonaws.com", request: map[string]any{"keyId": key}})
		send(busyEvent{name: "RetireGrant", source: "kms.amazonaws.com", request: map[string]any{"keyId": key}})
		if minute%5 == 0 {
			var instance string
			net.mutate(func(n *busyNet) { instance, _ = newNode(n) })
			send(ec2Event("CreateFleet", map[string]any{"type": "instant"}, map[string]any{"fleetId": "fleet-" + instance,
				"fleetInstanceSet": map[string]any{"item": []any{map[string]any{"instanceIds": map[string]any{"item": []any{instance}}}}}}))
		}
		if minute%5 == 2 && len(nodes) > 45 {
			old := nodes[0]
			nodes = nodes[1:]
			net.mutate(func(n *busyNet) {
				for id, eni := range n.interfaces {
					if eni.instance == old {
						delete(n.interfaces, id)
					}
				}
			})
			send(ec2Event("TerminateInstances", map[string]any{"instancesSet": map[string]any{"items": []any{map[string]any{"instanceId": old}}}}, nil))
		}
		if minute%60 == 30 {
			send(ec2Event("CreateFleet", map[string]any{"type": "request"}, map[string]any{"fleetId": fmt.Sprintf("fleet-request-%d", minute)}))
		}
		if minute%10 == 3 {
			send(ec2Event("CreateTags", map[string]any{"resourcesSet": map[string]any{"items": []any{map[string]any{"resourceId": nodes[len(nodes)-1]}}},
				"tagSet": map[string]any{"items": []any{map[string]any{"key": "karpenter.sh/nodeclaim", "value": "default"}}}}, nil))
		}
	}

	ingressRequest := func(group string, port int) map[string]any {
		return map[string]any{"groupId": group, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp", "fromPort": port, "toPort": port,
			"ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}
	}
	storedGroupPorts := func(group string) ([]int, bool) {
		stored, _ := r.vpc(t, account, region)
		resource, ok := stored[net.arn("security-group", group)]
		if !ok {
			return nil, false
		}
		return openPorts(resource), true
	}
	storedInterfaceGroups := func(eni string) []string {
		stored, _ := r.vpc(t, account, region)
		var out []string
		for _, relation := range stored[net.arn("network-interface", eni)].Relations {
			if relation.Type == model.RelationSecurityGroup {
				out = append(out, relation.Target[strings.LastIndex(relation.Target, "/")+1:])
			}
		}
		sort.Strings(out)
		return out
	}
	securityChanges := 0
	// securityChange toggles 5432 on a service group, or swaps the groups
	// of a service group's long-lived interface.
	securityChange := func(step int) {
		securityChanges++
		index := step % 5
		group := busyServiceGroup(index)
		if step%3 == 2 {
			eni := fmt.Sprintf("eni-0b05e0000000a%04d", index)
			want := []string{group}
			net.mutate(func(n *busyNet) {
				if len(n.interfaces[eni].groups) == 1 {
					want = []string{group, busyServiceGroup((index + 1) % 5)}
				}
				sort.Strings(want)
				n.interfaces[eni].groups = append([]string(nil), want...)
			})
			items := []any{}
			for _, id := range want {
				items = append(items, map[string]any{"groupId": id})
			}
			send(ec2Event("ModifyNetworkInterfaceAttribute", map[string]any{"networkInterfaceId": eni, "groupSet": map[string]any{"items": items}}, nil))
			expect("interface "+eni+" groups "+strings.Join(want, ","), 6*time.Minute, false, func() (bool, string) {
				got := storedInterfaceGroups(eni)
				return strings.Join(got, ",") == strings.Join(want, ","), "stored " + strings.Join(got, ",")
			})
			return
		}
		open := false
		net.mutate(func(n *busyNet) {
			open = !n.groups[group][5432]
			if open {
				n.groups[group][5432] = true
			} else {
				delete(n.groups[group], 5432)
			}
		})
		name := "RevokeSecurityGroupIngress"
		if open {
			name = "AuthorizeSecurityGroupIngress"
		}
		send(ec2Event(name, ingressRequest(group, 5432), map[string]any{"_return": true}))
		expect(fmt.Sprintf("%s %s 5432", name, group), 6*time.Minute, false, func() (bool, string) {
			ports, ok := storedGroupPorts(group)
			return ok && hasPort(ports, 5432) == open, fmt.Sprintf("stored ports %v", ports)
		})
	}

	internetPath := func() issues.Rule {
		for _, rule := range rules.All() {
			if rule.ID() == "internet-path-sensitive-port" {
				return rule
			}
		}
		t.Fatal("no internet path rule")
		return nil
	}()
	source := issues.NewSnapshotSource(r.store)
	pathFindings := func() map[string]string {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]string{}
		for _, finding := range internetPath.Evaluate(view) {
			found[finding.Owner] = finding.Title
		}
		return found
	}
	mentions := func(found map[string]string, words ...string) bool {
		for owner, title := range found {
			text := owner + " " + title
			all := true
			for _, word := range words {
				all = all && strings.Contains(text, word)
			}
			if all {
				return true
			}
		}
		return false
	}

	// storedChangeIDs reads the stored changes an hour at a time: one read
	// of the whole day would stop at the store's read cap.
	truncatedReads := 0
	storedChangeIDs := func(from, to time.Time) map[string]int {
		out := map[string]int{}
		for at := from; at.Before(to); at = at.Add(time.Hour) {
			until := at.Add(time.Hour)
			if until.After(to) {
				until = to
			}
			result, err := r.store.Changes(context.Background(), snapshot.Query{Account: account, Region: region}, at, until)
			if err != nil {
				t.Fatal(err)
			}
			if result.Truncated {
				truncatedReads++
			}
			for _, change := range result.Changes {
				out[change.ID]++
			}
		}
		return out
	}

	type planSample struct {
		At        string              `json:"at"`
		Plan      collect.StretchPlan `json:"plan"`
		Projected int64               `json:"projected"`
		Reason    string              `json:"reason"`
		FirstDay  bool                `json:"first_day"`
		Steady24h int64               `json:"steady_24h"`
	}
	var plans []planSample
	var apiMismatch []string
	sampleAPI := func() {
		totals, _ := callcost.SteadyTotals(context.Background(), r.ledger, scope, clock.Now())
		view, err := callcost.Read(context.Background(), callcost.Inputs{Ledger: r.ledger, Scope: scope, Snapshots: r.store, Accounts: []string{account},
			CallsPerDay: 20000, Now: clock.Now(), Stretched: r.scheduler.Stretched, Plans: r.scheduler.Plans})
		if err != nil {
			problems = append(problems, "the cost answer failed: "+err.Error())
			return
		}
		encoded, _ := json.Marshal(view)
		var doc struct {
			Plans []struct {
				Account   string              `json:"account"`
				Plan      collect.StretchPlan `json:"plan"`
				Projected int64               `json:"projected_calls_per_day"`
				Target    int                 `json:"target"`
				Reason    string              `json:"reason"`
				FirstDay  bool                `json:"first_day"`
			} `json:"plans"`
		}
		_ = json.Unmarshal(encoded, &doc)
		held := r.scheduler.Plans()[account]
		if len(doc.Plans) != 1 {
			apiMismatch = append(apiMismatch, fmt.Sprintf("%s: plans[] holds %d entries", clock.Now().Format("15:04"), len(doc.Plans)))
			return
		}
		got := doc.Plans[0]
		if got.Account != account || got.Plan != held.Plan || got.Projected != held.ProjectedCalls || got.Reason != held.Reason || got.Target != 20000 {
			apiMismatch = append(apiMismatch, fmt.Sprintf("%s: plans[] %+v, scheduler %+v", clock.Now().Format("15:04"), got, held))
		}
		switch got.Reason {
		case collect.PlanWithinTarget:
			if got.Plan != (collect.StretchPlan{Quiet: 1, Healthy: 1, Rotation: 1, Inventory: 1}) || got.Projected > 20000 {
				apiMismatch = append(apiMismatch, fmt.Sprintf("%s: within_target with plan %+v and %d projected", clock.Now().Format("15:04"), got.Plan, got.Projected))
			}
		case collect.PlanDailyTarget:
			if got.Projected > 20000 {
				apiMismatch = append(apiMismatch, fmt.Sprintf("%s: daily_target with %d projected", clock.Now().Format("15:04"), got.Projected))
			}
		}
		plans = append(plans, planSample{At: clock.Now().Sub(start).String(), Plan: got.Plan, Projected: got.Projected, Reason: got.Reason,
			FirstDay: got.FirstDay, Steady24h: totals[account]})
	}

	// Two hours of history before the account is connected.
	for at := start.Add(-2 * time.Hour); at.Before(start); at = at.Add(time.Minute) {
		churn()
	}
	net.mutate(func(n *busyNet) {
		for index := range n.events {
			offset := time.Duration(len(n.events)-index) * (2 * time.Hour) / time.Duration(len(n.events))
			n.events[index].at = start.Add(-offset).Truncate(time.Second)
		}
	})
	historyEnd := len(delivered) + len(routine)

	lateSchedule := []struct{ deliver, lateness time.Duration }{
		{4*time.Hour + time.Minute, 34 * time.Minute}, {10*time.Hour + 6*time.Minute, 35 * time.Minute}, {16*time.Hour + 11*time.Minute, 20 * time.Minute}}
	var exposedBefore, publicBefore map[string]string
	lateIDs := map[string]time.Duration{}
	end := start.Add(settle + measure)
	lastMinute := start
	nextSample := start.Add(settle)
	for ; clock.Now().Before(end); clock.Advance(10 * time.Second) {
		now := clock.Now()
		if now.Sub(lastMinute) >= time.Minute {
			lastMinute = lastMinute.Add(time.Minute)
			churn()
			elapsed := now.Sub(start)
			if elapsed >= settle {
				into := elapsed - settle
				if into%(20*time.Minute) == 0 {
					securityChange(int(into / (20 * time.Minute)))
				}
				// Late events: the change happens in AWS at its event time and
				// CloudTrail delivers it lateness later.
				for _, item := range lateSchedule {
					port := 9200 + int(item.deliver.Hours())
					if into == item.deliver-item.lateness {
						net.mutate(func(n *busyNet) { n.groups[late][port] = true })
					}
					if into != item.deliver {
						continue
					}
					id := fmt.Sprintf("late-tags-%02d-%d", int(item.lateness.Minutes()), int(item.deliver.Hours()))
					net.deliver(busyEvent{id: id, name: "CreateTags", source: "ec2.amazonaws.com", at: now.Add(-item.lateness),
						request: map[string]any{"resourcesSet": map[string]any{"items": []any{map[string]any{"resourceId": nodes[0]}}}}})
					delivered[id] = now
					lateIDs[id] = item.lateness
					securityID := fmt.Sprintf("late-ingress-%02d-%d", int(item.lateness.Minutes()), int(item.deliver.Hours()))
					net.deliver(busyEvent{id: securityID, name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com", at: now.Add(-item.lateness),
						request: ingressRequest(late, port)})
					delivered[securityID] = now
					lateIDs[securityID] = item.lateness
					// Accepted residual: a security event delivered more than 5
					// minutes behind the newest is read by the next sweep.
					expect(fmt.Sprintf("late %s ingress %d on %s", item.lateness, port, late), 16*time.Minute, true, func() (bool, string) {
						ports, _ := storedGroupPorts(late)
						return hasPort(ports, port), fmt.Sprintf("stored ports %v", ports)
					})
				}
				switch into {
				case 6 * time.Hour:
					exposedBefore = pathFindings()
					if mentions(exposedBefore, exposed) {
						problems = append(problems, "before the subnet moved, the exposed interface already had an internet path finding")
					}
					net.mutate(func(n *busyNet) {
						delete(n.tables[busyPrivateTable].subnets, busyPrivateSubnet)
						n.tables[busyPublicTable].subnets[busyPrivateSubnet] = true
					})
					send(ec2Event("ReplaceRouteTableAssociation", map[string]any{"associationId": "rtbassoc-" + busyPrivateSubnet, "routeTableId": busyPublicTable},
						map[string]any{"newAssociationId": "rtbassoc-" + busyPrivateSubnet}))
					expect("subnet moved onto the internet route: exposed interface flagged", 6*time.Minute, false, func() (bool, string) {
						found := pathFindings()
						return mentions(found, exposed) || len(found) > len(exposedBefore), fmt.Sprintf("%d findings (before %d): %v", len(found), len(exposedBefore), found)
					})
				case 7 * time.Hour:
					net.mutate(func(n *busyNet) {
						delete(n.tables[busyPublicTable].subnets, busyPrivateSubnet)
						n.tables[busyPrivateTable].subnets[busyPrivateSubnet] = true
					})
					send(ec2Event("ReplaceRouteTableAssociation", map[string]any{"associationId": "rtbassoc-" + busyPrivateSubnet, "routeTableId": busyPrivateTable},
						map[string]any{"newAssociationId": "rtbassoc-" + busyPrivateSubnet}))
					expect("subnet moved back behind NAT: no internet path for the exposed interface", 6*time.Minute, false, func() (bool, string) {
						found := pathFindings()
						return !mentions(found, exposed) && len(found) <= len(exposedBefore), fmt.Sprintf("%d findings: %v", len(found), found)
					})
				case 9 * time.Hour:
					publicBefore = pathFindings()
					net.mutate(func(n *busyNet) { n.groups[busyPublicGroup][3389] = true })
					send(ec2Event("AuthorizeSecurityGroupIngress", ingressRequest(busyPublicGroup, 3389), map[string]any{"_return": true}))
					expect("public group opened on 3389: flagged", 6*time.Minute, false, func() (bool, string) {
						found := pathFindings()
						ports, _ := storedGroupPorts(busyPublicGroup)
						return hasPort(ports, 3389) && (mentions(found, "3389") || len(found) > len(publicBefore)),
							fmt.Sprintf("stored ports %v; %d findings (before %d): %v", ports, len(found), len(publicBefore), found)
					})
				}
			}
		}
		r.scheduler.RunDue(context.Background())
		for _, check := range checks {
			if !check.done && !clock.Now().Before(check.due) {
				check.done = true
				check.ok, check.detail = check.check()
			}
		}
		if !clock.Now().Before(nextSample) {
			sampleAPI()
			nextSample = nextSample.Add(time.Hour)
		}
	}
	sampleAPI()

	// Every check, with its delay budget.
	var checkRows []map[string]any
	missed := 0
	for _, check := range checks {
		if !check.done {
			check.done = true
			check.ok, check.detail = check.check()
		}
		if !check.ok {
			missed++
			problems = append(problems, fmt.Sprintf("%s at +%s: not in the store by +%s (%s)", check.what, check.at.Sub(start), check.due.Sub(start), check.detail))
		}
		checkRows = append(checkRows, map[string]any{"what": check.what, "at": check.at.Sub(start).String(), "ok": check.ok, "detail": check.detail,
			"budget": check.due.Sub(check.at).String(), "residual": check.residual})
	}

	// In and out: every delivered event that is not routine is stored
	// exactly once; late ones too.
	stored := storedChangeIDs(start.Add(-3*time.Hour), end.Add(time.Hour))
	missing, doubled := 0, 0
	var missingSample []string
	settledBy := end.Add(-40 * time.Minute)
	for id, at := range delivered {
		if at.After(settledBy) {
			continue
		}
		switch stored[id] {
		case 0:
			missing++
			if len(missingSample) < 10 {
				missingSample = append(missingSample, id)
			}
		case 1:
		default:
			doubled++
		}
	}
	routineStored := 0
	for id := range routine {
		if stored[id] > 0 {
			routineStored++
		}
	}
	lateRows := map[string]any{}
	for id, lateness := range lateIDs {
		lateRows[id] = map[string]any{"lateness": lateness.String(), "stored": stored[id]}
		if stored[id] != 1 {
			problems = append(problems, fmt.Sprintf("the event delivered %s late (%s) is stored %d times; want once", lateness, id, stored[id]))
		}
	}
	if truncatedReads > 0 {
		problems = append(problems, fmt.Sprintf("%d hourly change reads stopped at the read cap: the stored count is not whole", truncatedReads))
	}
	if missing > 0 || doubled > 0 {
		problems = append(problems, fmt.Sprintf("of %d delivered events, %d are not stored (%v) and %d stored more than once", len(delivered), missing, missingSample, doubled))
	}

	// The day: the projection the cost answer gives and the calls the
	// ledger measured over the last 24 hours, catch-up left out.
	steady, err := callcost.SteadyTotals(context.Background(), r.ledger, scope, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := r.ledger.AWSCallCounts(context.Background(), scope, storage.AWSCallCountQuery{Since: clock.Now().Add(-24 * time.Hour).Truncate(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	bySource := map[string]int64{}
	for _, row := range rows {
		if row.Hour.Before(clock.Now().Add(-24 * time.Hour)) {
			continue
		}
		bySource[row.Source] += row.Calls
	}
	measured := steady[account]
	final := r.scheduler.Plans()[account]
	most := collect.StretchPlan{Quiet: 4, Healthy: 2, Rotation: 1, Inventory: 1}
	var overTarget []string
	for _, sample := range plans {
		if sample.Projected > 20000 {
			overTarget = append(overTarget, fmt.Sprintf("%s: %d (%s)", sample.At, sample.Projected, sample.Reason))
		}
	}
	if len(overTarget) > 0 {
		problems = append(problems, fmt.Sprintf("the cost answer projected the day over 20,000 at %d hourly samples: %v", len(overTarget), overTarget))
	}
	if final.Plan.Quiet > most.Quiet || final.Plan.Healthy > most.Healthy || final.Plan.Rotation > most.Rotation || final.Plan.Inventory > most.Inventory {
		problems = append(problems, fmt.Sprintf("the day ends at plan %+v (%s); want {4,2,1,1} or milder", final.Plan, final.Reason))
	}
	if measure >= 24*time.Hour && measured > 20000 {
		problems = append(problems, fmt.Sprintf("the measured day is %d calls; over the 20,000 target", measured))
	}
	// Once the first day and the hot spell are behind it, the projected
	// day is the day the ledger measured: re-reads and the feed's span
	// included.
	if settle >= 8*time.Hour && measure >= 24*time.Hour && measured > 0 {
		if gap := float64(final.ProjectedCalls-measured) / float64(measured); gap < -0.05 || gap > 0.05 {
			problems = append(problems, fmt.Sprintf("the projected day (%d) is %.1f%% off the measured day (%d); want within 5%%", final.ProjectedCalls, 100*gap, measured))
		}
	}
	if len(apiMismatch) > 0 {
		problems = append(problems, fmt.Sprintf("plans[] disagrees with the scheduler at %d samples: %v", len(apiMismatch), apiMismatch))
	}
	slowed := []string{}
	for _, read := range r.scheduler.SlowedReads(context.Background()) {
		slowed = append(slowed, read.Service+"/"+read.Why)
	}
	window := clock.Now().Add(-24 * time.Hour)
	// Routine churn re-reads nothing: the whole network is read on its
	// cadence, for the one request fleet an hour that names no instance
	// (merged in its 15-minute window) and the two subnet moves; KMS
	// grants never wake the key read.
	netCalls := net.take()
	runs := r.unitRuns(window, clock.Now())
	hours := int((settle + measure) / time.Hour)
	if whole := netCalls["DescribeSecurityGroups"]; whole > hours+2+8 {
		problems = append(problems, fmt.Sprintf("the whole network was read %d times in %d hours; want at most %d (cadence, one request fleet an hour, two subnet moves)", whole, hours, hours+2+8))
	}
	if kms := runs[region+"/kms"]; kms > 6 {
		problems = append(problems, fmt.Sprintf("the key read ran %d times in 24 hours of grant churn; want its cadence only", kms))
	}
	out.put("busy_churn_day", map[string]any{
		"target_groups": groups, "unhealthy": unhealthy, "measured_hours": measure.Hours(), "settle_hours": settle.Hours(), "regions": r.target.Regions,
		"events_delivered": len(delivered) + len(routine) - historyEnd, "history_events": historyEnd, "routine_events": len(routine),
		"routine_stored": routineStored, "security_changes": securityChanges,
		"measured_calls_24h": measured, "measured_by_source": bySource,
		"projected_final": final, "plan_samples": plans, "slowed_reads": slowed,
		"unit_runs_24h": runs, "net_calls": netCalls,
		"checks": checkRows, "missed_checks": missed, "late_events": lateRows,
		"events_not_stored": missing, "events_stored_twice": doubled, "truncated_change_reads": truncatedReads,
		"problems": problems})
	t.Logf("measured %d calls in the last 24 h; projected %d at %+v (%s)", measured, final.ProjectedCalls, final.Plan, final.Reason)
	for _, problem := range problems {
		t.Error(problem)
	}
}
