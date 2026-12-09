package awsreplicas

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// TestAWSInterfaceReachabilityOnTheNextPoll runs one account's Region on
// the shipped cadences and the 20,000-call target, into Postgres, with the
// real collector, scheduler and internet-path rule, while interfaces change
// the way people, ECS and EC2 change them:
//
//   - an interface created detached in a public subnet with SSH open, given
//     an Elastic IP while detached (nothing to flag yet), then attached:
//     flagged on the next poll;
//   - a Fargate-style interface created by ECS with a public address in the
//     public subnet: flagged on the next poll;
//   - a stopped public instance started (its address comes back): flagged on
//     the next poll, read by the instance;
//   - one poll holding an ID EC2 refuses as malformed, IDs that are not IDs
//     (hidden, an address), an interface's groups changed and a group opened:
//     the group and the interface are stored and flagged on the next poll;
//   - dry runs and failed calls: no read beyond the cadence;
//   - a detach that names only its attachment: the finding clears within 15
//     minutes and one poll.
func TestAWSInterfaceReachabilityOnTheNextPoll(t *testing.T) {
	dsn, out := busyDir(t, "interface-reachability")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour)}
	start := clock.Now()
	fake.SetClock(clock.Now)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)
	const (
		stoppedInstance = "i-0b05e00000a000002"
		stoppedENI      = "eni-0b05e0000000b0002"
		detachENI       = "eni-0b05e0000000b0003"
		detachInstance  = "i-0b05e00000a000003"
		svcENI          = "eni-0b05e0000000b0004"
		refusedENI      = "eni-0b05e0000000b00ff"
		detachENI2      = "eni-0b05e0000000b0007"
		detachInstance2 = "i-0b05e00000a000007"
	)
	opened := busyServiceGroup(7)
	net.mutate(func(n *busyNet) {
		// A stopped instance in the public subnet with SSH open: no public
		// address while it is stopped.
		n.interfaces[stoppedENI] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyAdminGroup}, instance: stoppedInstance}
		// A running public instance with SSH open, detached later.
		n.interfaces[detachENI] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyAdminGroup}, instance: detachInstance, public: true}
		// A public interface on a service group, opened to 3306 later; and
		// an interface whose groups change in the same poll.
		n.groups[opened] = map[int]bool{}
		n.interfaces["eni-0b05e0000000b0005"] = &busyInterface{subnet: busyPublicSubnet, groups: []string{opened}, public: true}
		n.interfaces[svcENI] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyServiceGroup(6)}, public: true}
		n.refused[refusedENI] = true
		n.interfaces[detachENI2] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyAdminGroup}, instance: detachInstance2, public: true}
	})
	r := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, true)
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
	flagged := func(words ...string) (bool, string) {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, finding := range internetPath.Evaluate(view) {
			// A group's issue names the interfaces it opens in its evidence.
			text := finding.Owner + " " + finding.Title
			for _, evidence := range finding.Evidence {
				text += " " + evidence.Text
			}
			titles = append(titles, text)
			all := true
			for _, word := range words {
				all = all && strings.Contains(text, word)
			}
			if all {
				return true, finding.Title
			}
		}
		return false, strings.Join(titles, " | ")
	}
	storedENI := func(id string) (model.Resource, bool) {
		stored, _ := r.vpc(t, account, region)
		resource, ok := stored[net.arn("network-interface", id)]
		return resource, ok
	}
	tick := func(duration time.Duration, each func()) {
		for end := clock.Now().Add(duration); clock.Now().Before(end); clock.Advance(10 * time.Second) {
			r.scheduler.RunDue(context.Background())
			if each != nil {
				each()
			}
		}
	}
	ec2Event := func(name string, request, response map[string]any) busyEvent {
		return busyEvent{name: name, source: "ec2.amazonaws.com", request: request, response: response, userAgent: "aws-cli/2.17"}
	}
	var problems []string
	var rows []map[string]any
	// until watches the store each tick from now until budget has passed and
	// reports when check first held (zero if never).
	until := func(budget time.Duration, check func() bool) (time.Duration, bool) {
		from := clock.Now()
		var at time.Duration
		held := false
		tick(budget, func() {
			if !held && check() {
				held, at = true, clock.Now().Sub(from)
			}
		})
		return at, held
	}
	nextPoll := 6 * time.Minute
	record := func(what string, at time.Duration, held bool, budget time.Duration, detail string) {
		rows = append(rows, map[string]any{"check": what, "ok": held, "after": at.String(), "budget": budget.String(), "detail": detail})
		if !held {
			problems = append(problems, fmt.Sprintf("%s: not within %s (%s)", what, budget, detail))
		}
	}

	tick(90*time.Minute, nil) // the first read and its catch-up
	if ok, title := flagged(stoppedENI); ok {
		problems = append(problems, "the stopped instance's interface is flagged before it starts: "+title)
	}
	if ok, _ := flagged(detachENI); !ok {
		problems = append(problems, "the running public instance with SSH open is not flagged after the first read")
	}

	// 1. Security's scenario: created detached, an Elastic IP, then attached.
	created := "eni-0b05e0000000c0001"
	net.mutate(func(n *busyNet) {
		n.interfaces[created] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyAdminGroup}, detached: true}
	})
	net.deliver(ec2Event("CreateNetworkInterface", map[string]any{"subnetId": busyPublicSubnet, "groupSet": map[string]any{"items": []any{map[string]any{"groupId": busyAdminGroup}}}},
		map[string]any{"networkInterface": map[string]any{"networkInterfaceId": created, "status": "pending"}}))
	at, held := until(nextPoll, func() bool { resource, ok := storedENI(created); return ok && resource.State == "available" })
	record("created detached interface stored on the next poll", at, held, nextPoll, "")
	if ok, title := flagged(created); ok {
		problems = append(problems, "the detached interface is flagged before it carries traffic: "+title)
	}
	tick(4*time.Minute, nil)
	net.mutate(func(n *busyNet) { n.interfaces[created].public = true })
	net.deliver(ec2Event("AssociateAddress", map[string]any{"allocationId": "eipalloc-0b05e000000000001", "networkInterfaceId": created},
		map[string]any{"associationId": "eipassoc-0b05e000000000001", "_return": true}))
	at, held = until(nextPoll, func() bool {
		resource, ok := storedENI(created)
		return ok && resource.Attributes[model.AttrPublicIP] == "yes"
	})
	record("Elastic IP on the detached interface stored on the next poll", at, held, nextPoll, "")
	if ok, title := flagged(created); ok {
		problems = append(problems, "the detached interface with an Elastic IP is flagged while detached: "+title)
	}
	tick(4*time.Minute, nil)
	attachedAt := clock.Now()
	net.mutate(func(n *busyNet) {
		n.interfaces[created].detached, n.interfaces[created].instance = false, "i-0b05e00000a000001"
	})
	net.deliver(ec2Event("AttachNetworkInterface", map[string]any{"networkInterfaceId": created, "instanceId": "i-0b05e00000a000001", "deviceIndex": 1},
		map[string]any{"attachmentId": "eni-attach-0b05e000000000001"}))
	var title string
	at, held = until(nextPoll, func() bool { var ok bool; ok, title = flagged(created); return ok })
	record("attached interface with an Elastic IP and SSH open flagged on the next poll", at, held, nextPoll, title)
	securityReads := net.interfaceReadsNaming(created, start)

	// 2. A Fargate-style interface: ECS creates it with a public address.
	tick(4*time.Minute, nil)
	fargate := "eni-0b05e0000000c0002"
	net.mutate(func(n *busyNet) {
		n.interfaces[fargate] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyAdminGroup}, public: true, requester: "578734482556"}
	})
	event := ec2Event("CreateNetworkInterface", map[string]any{"subnetId": busyPublicSubnet, "groupSet": map[string]any{"items": []any{map[string]any{"groupId": busyAdminGroup}}},
		"description": "arn:aws:ecs:us-east-1:111122223333:attachment/0b05e000-0000-4000-8000-000000000002"},
		map[string]any{"networkInterface": map[string]any{"networkInterfaceId": fargate, "interfaceType": "interface", "requesterManaged": true}})
	event.userAgent, event.principal = "ecs.amazonaws.com", "arn:aws:sts::111122223333:assumed-role/AWSServiceRoleForECS/ecs-service-scheduler"
	net.deliver(event)
	at, held = until(nextPoll, func() bool { var ok bool; ok, title = flagged(fargate); return ok })
	record("Fargate-style interface with a public address flagged on the next poll", at, held, nextPoll, title)

	// 3. A stopped public instance started: its address comes back.
	tick(4*time.Minute, nil)
	net.mutate(func(n *busyNet) { n.interfaces[stoppedENI].public = true })
	net.take()
	net.deliver(ec2Event("StartInstances", map[string]any{"instancesSet": map[string]any{"items": []any{map[string]any{"instanceId": stoppedInstance}}}},
		map[string]any{"instancesSet": map[string]any{"items": []any{map[string]any{"instanceId": stoppedInstance, "currentState": map[string]any{"name": "pending"}}}}}))
	at, held = until(nextPoll, func() bool { var ok bool; ok, title = flagged(stoppedENI); return ok })
	startCalls := net.take()
	record("started public instance flagged on the next poll", at, held, nextPoll, title)
	if startCalls["DescribeNetworkInterfaces/instances"] == 0 {
		problems = append(problems, fmt.Sprintf("StartInstances read no interface by its instance (calls %v)", startCalls))
	}

	// 4a. One poll: an ID EC2 refuses as malformed, an interface's groups
	// changed and a group opened, all read by name.
	tick(4*time.Minute, nil)
	net.take()
	net.mutate(func(n *busyNet) {
		n.groups[opened][3306] = true
		n.interfaces[svcENI].groups = []string{busyAdminGroup}
	})
	net.deliver(ec2Event("ModifyNetworkInterfaceAttribute", map[string]any{"networkInterfaceId": refusedENI, "sourceDestCheck": map[string]any{"value": false}}, nil))
	net.deliver(ec2Event("ModifyNetworkInterfaceAttribute", map[string]any{"networkInterfaceId": svcENI, "groupSet": map[string]any{"items": []any{map[string]any{"groupId": busyAdminGroup}}}}, nil))
	net.deliver(ec2Event("AuthorizeSecurityGroupIngress", map[string]any{"groupId": opened, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp",
		"fromPort": 3306, "toPort": 3306, "ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}, map[string]any{"_return": true}))
	mixedFrom := clock.Now()
	groupInStore := func(group string, port int) func() bool {
		return func() bool {
			stored, _ := r.vpc(t, account, region)
			return hasPort(openPorts(stored[net.arn("security-group", group)]), port)
		}
	}
	var groupAt, ifaceAt time.Duration
	groupHeld, ifaceHeld := false, false
	tick(nextPoll, func() {
		if !groupHeld && groupInStore(opened, 3306)() {
			groupHeld, groupAt = true, clock.Now().Sub(mixedFrom)
		}
		if !ifaceHeld {
			resource, _ := storedENI(svcENI)
			for _, relation := range resource.Relations {
				if relation.Type == model.RelationSecurityGroup && strings.HasSuffix(relation.Target, busyAdminGroup) {
					ifaceHeld, ifaceAt = true, clock.Now().Sub(mixedFrom)
				}
			}
		}
	})
	mixedCalls := net.take()
	refusedReads := net.interfaceReadsNaming(refusedENI, mixedFrom)
	svcReads := net.interfaceReadsNaming(svcENI, mixedFrom)
	record("group opened to 3306 in a poll with a refused interface ID stored on the next poll", groupAt, groupHeld, nextPoll, fmt.Sprintf("calls %v", mixedCalls))
	record("interface groups changed in the same poll stored on the next poll", ifaceAt, ifaceHeld, nextPoll,
		fmt.Sprintf("reads naming the refused ID %v, naming the changed one %v", clockTimes(refusedReads), clockTimes(svcReads)))
	if mixedCalls["DescribeSecurityGroups/filtered"] == 0 || mixedCalls["DescribeNetworkInterfaces/filtered"] < 2 {
		problems = append(problems, fmt.Sprintf("the poll with a refused ID was not read by name, group and interfaces one by one (calls %v)", mixedCalls))
	}
	openedFlagged, openedTitle := flagged("3306")
	if !openedFlagged {
		problems = append(problems, "the group opened to 3306 on a public interface is not flagged after the next poll: "+openedTitle)
	}
	if _, ok := storedENI(refusedENI); ok {
		problems = append(problems, "the interface EC2 refused is stored")
	}

	// 4b. One poll: IDs that are not IDs (hidden, an address) and a group
	// opened. They name nothing usable and can open a path: the network is
	// read whole on the next poll.
	tick(4*time.Minute, nil)
	net.take()
	hiddenGroup := busyServiceGroup(8)
	net.mutate(func(n *busyNet) {
		n.groups[hiddenGroup] = map[int]bool{}
		n.interfaces["eni-0b05e0000000b0006"] = &busyInterface{subnet: busyPublicSubnet, groups: []string{hiddenGroup}, public: true}
	})
	tick(20*time.Minute, nil) // a whole read stores the new group
	net.take()
	net.mutate(func(n *busyNet) { n.groups[hiddenGroup][6379] = true })
	net.deliver(ec2Event("AttachNetworkInterface", map[string]any{"networkInterfaceId": "eni-HIDDEN_DUE_TO_SECURITY_REASONS", "instanceId": "HIDDEN_DUE_TO_SECURITY_REASONS", "deviceIndex": 1}, nil))
	net.deliver(ec2Event("AssociateAddress", map[string]any{"allocationId": "eipalloc-0b05e000000000002", "instanceId": "100.97.97.146"}, nil))
	net.deliver(ec2Event("AuthorizeSecurityGroupIngress", map[string]any{"groupId": hiddenGroup, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp",
		"fromPort": 6379, "toPort": 6379, "ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}, map[string]any{"_return": true}))
	at, held = until(nextPoll, groupInStore(hiddenGroup, 6379))
	hiddenCalls := net.take()
	record("group opened to 6379 in a poll with hidden and address IDs stored on the next poll", at, held, nextPoll, fmt.Sprintf("calls %v", hiddenCalls))
	if ok, title := flagged("6379"); !ok {
		problems = append(problems, "the group opened to 6379 on a public interface is not flagged after the next poll: "+title)
	}

	// 5. Dry runs and failed calls read nothing beyond the cadence: an hour
	// of them against a quiet hour.
	tick(10*time.Minute, nil)
	net.take()
	quietFrom := clock.Now()
	tick(time.Hour, nil)
	quiet := net.take()
	quietRuns := r.unitRuns(quietFrom, clock.Now())
	failedFrom := clock.Now()
	failedSent := 0
	tick(time.Hour, func() {
		if clock.Now().Second() != 0 || clock.Now().Minute()%5 != 1 {
			return
		}
		for _, item := range []struct {
			name, code string
			request    map[string]any
		}{
			{"RunInstances", "Client.DryRunOperation", map[string]any{"dryRun": true, "instanceType": "m6i.large"}},
			{"CreateFleet", "Client.DryRunOperation", map[string]any{"dryRun": true, "type": "instant"}},
			{"CreateNetworkInterface", "Client.DryRunOperation", map[string]any{"dryRun": true, "subnetId": busyPublicSubnet}},
			{"RunInstances", "Server.InsufficientInstanceCapacity", map[string]any{"instanceType": "p5.48xlarge"}},
			{"AttachNetworkInterface", "Client.InvalidParameterValue", map[string]any{"networkInterfaceId": svcENI, "instanceId": detachInstance, "deviceIndex": 9}},
			{"AuthorizeSecurityGroupIngress", "Client.InvalidPermission.Duplicate", map[string]any{"groupId": opened}},
			{"StartInstances", "Client.IncorrectInstanceState", map[string]any{"instancesSet": map[string]any{"items": []any{map[string]any{"instanceId": detachInstance}}}}},
		} {
			event := ec2Event(item.name, item.request, nil)
			event.errorCode = item.code
			net.deliver(event)
			failedSent++
		}
	})
	failed := net.take()
	failedRuns := r.unitRuns(failedFrom, clock.Now())
	extra := map[string][2]int{}
	for _, key := range []string{"DescribeNetworkInterfaces/filtered", "DescribeNetworkInterfaces/instances", "DescribeNetworkInterfaces/ids", "DescribeSecurityGroups/filtered",
		"DescribeRouteTables/filtered", "DescribeSecurityGroups", "DescribeNetworkInterfaces"} {
		if failed[key] > quiet[key] {
			extra[key] = [2]int{quiet[key], failed[key]}
		}
	}
	for _, unit := range []string{region + "/vpc", region + "/ec2", region + "/network-acls"} {
		if failedRuns[unit] > quietRuns[unit] {
			extra["runs "+unit] = [2]int{quietRuns[unit], failedRuns[unit]}
		}
	}
	record("dry runs and failed calls read nothing beyond the cadence", 0, len(extra) == 0, time.Hour,
		fmt.Sprintf("%d failed events; quiet hour %v runs %v; failed hour %v runs %v; extra %v", failedSent, quiet, quietRuns, failed, failedRuns, extra))

	// 6. A detach naming only its attachment: the finding clears within 15
	// minutes and one poll.
	if ok, _ := flagged(detachENI); !ok {
		problems = append(problems, "the public instance is not flagged before its detach")
	}
	// Right after a whole read, so only the read the detach queues can
	// clear it before the cadence's next one.
	wholeReads := func() int {
		count := 0
		net.mutate(func(n *busyNet) { count = n.calls["DescribeNetworkInterfaces"] })
		return count
	}
	net.take()
	for waited := time.Duration(0); wholeReads() == 0 && waited < 2*time.Hour; waited += 10 * time.Second {
		tick(10*time.Second, nil)
	}
	lastWhole := clock.Now()
	tick(time.Minute, nil)
	net.take()
	detachAt := clock.Now()
	net.mutate(func(n *busyNet) { n.interfaces[detachENI].detached = true })
	net.deliver(ec2Event("DetachNetworkInterface", map[string]any{"attachmentId": "eni-attach-0b05e000000000003", "force": false}, map[string]any{"_return": true}))
	detachBudget := 15*time.Minute + 6*time.Minute
	at, held = until(detachBudget, func() bool { ok, _ := flagged(detachENI); return !ok })
	detachCalls := net.take()
	record("detached interface's finding cleared within 15 minutes and one poll", at, held, detachBudget,
		fmt.Sprintf("detach %s after the last whole read; calls over the budget %v", detachAt.Sub(lastWhole), detachCalls))

	// 6b. The same under interface churn (a created interface named every
	// minute, so the network is re-read by name every poll): the whole read
	// the detach queues waits for its 15-minute window and still runs.
	churnSeq := 0
	churn := func() {
		if clock.Now().Second() != 0 {
			return
		}
		churnSeq++
		eni := fmt.Sprintf("eni-0b05e0000000d%04d", churnSeq)
		net.mutate(func(n *busyNet) {
			n.interfaces[eni] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}}
		})
		net.deliver(ec2Event("CreateNetworkInterface", map[string]any{"subnetId": busyPrivateSubnet},
			map[string]any{"networkInterface": map[string]any{"networkInterfaceId": eni}}))
	}
	tick(20*time.Minute, churn)
	if ok, _ := flagged(detachInstance2); !ok {
		problems = append(problems, "the second public instance is not flagged before its detach")
	}
	net.take()
	detach2At := clock.Now()
	net.mutate(func(n *busyNet) { n.interfaces[detachENI2].detached = true })
	net.deliver(ec2Event("DetachNetworkInterface", map[string]any{"attachmentId": "eni-attach-0b05e000000000004", "force": false}, map[string]any{"_return": true}))
	var cleared2 time.Duration
	held2 := false
	tick(detachBudget, func() {
		churn()
		if !held2 {
			if ok, _ := flagged(detachInstance2); !ok {
				held2, cleared2 = true, clock.Now().Sub(detach2At)
			}
		}
	})
	churnCalls := net.take()
	record("under churn, detached interface's finding cleared within 15 minutes and one poll", cleared2, held2, detachBudget,
		fmt.Sprintf("calls over the budget %v", churnCalls))

	out.put("interface_reachability", map[string]any{"checks": rows, "problems": problems, "security_scenario_reads_naming_the_interface": clockTimes(securityReads),
		"attached_at": attachedAt.Sub(start).String(), "start_calls": startCalls, "mixed_poll_calls": mixedCalls, "hidden_poll_calls": hiddenCalls, "quiet_hour": quiet, "failed_hour": failed,
		"quiet_runs": quietRuns, "failed_runs": failedRuns})
	for _, problem := range problems {
		t.Error(problem)
	}
}
