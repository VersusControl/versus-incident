package collect

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// A write event re-reads a unit only when its event name changes something
// the unit reads. A busy account's own churn (nodes and functions creating
// and deleting network interfaces, the SSM agent checking in) changes none
// of the reads, so it re-reads nothing. Where the API accepts IDs, the
// re-read fetches only the resources the events named, all of a poll's
// events in one call; an event naming nothing usable re-reads the whole
// unit.

// churnEvents change nothing any unit reads: the private addresses the
// VPC CNI assigns to interfaces (unless one is moved from another
// interface, see reassigns), and the SSM agent's check-in. Interfaces
// coming, going, attaching and getting public or IPv6 addresses are not
// churn: they change what the internet-path rule judges (interfaceEvents).
var churnEvents = map[string]bool{
	"UpdateInstanceInformation": true, "AssignPrivateIpAddresses": true,
}

// interfaceEvents change whether a network interface is reachable from the
// internet: one created (a Fargate task's with a public address included),
// attached, detached or deleted, an IPv6 or Elastic IP address given or
// taken, a private address taken (the Elastic IP on it goes with it), a
// stopped instance started (it gets its public address back), or the
// interface's groups changed. The network read re-reads the interfaces
// they name, or the named instances' interfaces, by ID on the next poll.
var interfaceEvents = map[string]bool{
	"CreateNetworkInterface": true, "DeleteNetworkInterface": true, "AttachNetworkInterface": true, "DetachNetworkInterface": true,
	"AssignIpv6Addresses": true, "UnassignIpv6Addresses": true, "AssociateAddress": true, "DisassociateAddress": true,
	"UnassignPrivateIpAddresses": true, "StartInstances": true, "ModifyNetworkInterfaceAttribute": true,
}

// reassigns reports a private address moved onto an interface from
// another one (AssignPrivateIpAddresses with AllowReassignment): the
// Elastic IP associated with the address moves with it, so the interface
// that receives it can become reachable from the internet with no
// AssociateAddress event. It is an interface event that can open a path.
func reassigns(change model.Change) bool {
	return change.EventName == "AssignPrivateIpAddresses" && change.EventSource == "ec2.amazonaws.com" &&
		change.Fields[changes.FieldAllowReassignment] == "true"
}

// interfaceEvent reports a change the network read re-reads by the
// interfaces or instances it names.
func interfaceEvent(change model.Change) bool {
	return interfaceEvents[change.EventName] || reassigns(change)
}

// interfaceKinds are the resource kinds an interface event names that the
// network read fetches by ID, by the prefix of the IDs AWS issues: the
// interface, and an instance (by its attached interfaces).
var interfaceKinds = map[string]string{"network-interface": "eni", "instance": "i"}

// unitEvents are, by unit service, the events of its own API that change
// what it reads. A service not listed is changed by any write to its API,
// and a policy read by any event that can change a policy (policyEvent).
var unitEvents = map[string]func(name string) bool{
	"ec2":         instanceEvent,
	"vpc":         vpcEvent,
	serviceKMS:    keyEvent,
	serviceConfig: recorderEvent,
	"iam":         roleListEvent,
	"sns":         topicEvent,
	"elbv2":       targetGroupEvent,
	"cloudfront":  distributionEvent,
}

// nameHas reports whether an event name holds any of words, in any
// letter case.
func nameHas(name string, words ...string) bool {
	lower := strings.ToLower(name)
	for _, word := range words {
		if strings.Contains(lower, strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// topicEvent reports whether an SNS event changes the topics and
// subscriptions the SNS read lists (Subscribe, Unsubscribe, a topic's
// attributes). A mobile push endpoint or platform application is neither.
func topicEvent(name string) bool { return nameHas(name, "Topic", "Subscri") }

// loadBalancerSettings change a load balancer's own groups, subnets and
// address type: what the exposure rules judge it by.
var loadBalancerSettings = []string{"SetSecurityGroups", "SetSubnets", "SetIpAddressType"}

// targetGroupEvent reports whether a load balancing event changes the load
// balancers (their groups, subnets and address type included), target
// groups and targets the load balancer health read lists, or a listener
// that routes a balancer to its groups. A listener rule's conditions and
// actions are not read.
func targetGroupEvent(name string) bool {
	return nameHas(name, "LoadBalancer", "TargetGroup", "Targets", "Listener") || nameHas(name, loadBalancerSettings...)
}

// distributionEvent reports whether a CloudFront event changes the
// distributions the CloudFront read lists. An invalidation, a function or
// a cache policy does not.
func distributionEvent(name string) bool { return nameHas(name, "Distribution") }

// tagEvent reports whether an event is a tagging call: it sets or removes
// tags (TagResource, UntagResource, CreateTags, AddTagsToResource,
// ChangeTagsForResource, PutBucketTagging). A call that only names
// tagging, such as AWS Backup's AuthorizeRecoveryPointTagging, is not.
func tagEvent(name string) bool {
	return strings.HasPrefix(name, "Tag") || strings.HasPrefix(name, "Untag") || strings.Contains(name, "Tags") ||
		strings.HasSuffix(name, "Tagging") && (strings.HasPrefix(name, "Put") || strings.HasPrefix(name, "Delete"))
}

// recorderEvent reports whether an AWS Config event changes the recorders
// the Config read lists. Config rules submitting their evaluations
// (PutEvaluations, thousands a day in a busy account) change none.
func recorderEvent(name string) bool { return strings.Contains(name, "ConfigurationRecorder") }

// roleListEvent reports whether an IAM event can change the roles the IAM
// read lists. Instance profiles (Karpenter creates one and adds its node
// role to it for every node class) are not read.
func roleListEvent(name string) bool { return !strings.Contains(name, "InstanceProfile") }

// instanceEvent reports whether an EC2 event changes the instances the
// instance health read lists: launches (a fleet's included), state
// changes, settings, and the public address an instance holds.
func instanceEvent(name string) bool {
	return strings.Contains(name, "Instance") || strings.Contains(name, "Fleet") || name == "AssociateAddress" || name == "DisassociateAddress"
}

// vpcEvent reports whether an EC2 event changes the network the VPC read
// lists: VPCs, subnets, route tables, gateways, security groups, endpoints,
// peering, Elastic IPs, prefix lists, the interfaces an interface event
// names, and the interfaces of an instance launched (a spot or fleet
// request's later) or given other groups. Interfaces' private addresses
// are churn; network ACLs are their own read's.
func vpcEvent(name string) bool {
	if churnEvents[name] || strings.Contains(name, "NetworkAcl") {
		return false
	}
	if interfaceEvents[name] || instanceInterfaceEvents[name] || launchEvents[name] {
		return true
	}
	if strings.Contains(name, "NetworkInterface") {
		return false
	}
	return networkEvent(name) || strings.Contains(name, "PrefixList")
}

// instanceInterfaceEvents change what the exposure rules judge on an
// instance's network interfaces: a launch (RunInstances, or an instant
// CreateFleet) adds interfaces with their addresses and groups, and
// ModifyInstanceAttribute can swap the groups of the primary one.
var instanceInterfaceEvents = map[string]bool{"RunInstances": true, "CreateFleet": true, "ModifyInstanceAttribute": true}

// launchEvents start instances, now or later. The network read re-reads
// the interfaces of the instances a launch names; one that names none (a
// fleet or spot request that launches later) re-reads the whole network,
// merged within ChangeRereadWindow, since a busy cluster launches all day.
var launchEvents = map[string]bool{
	"RunInstances": true, "CreateFleet": true, "RequestSpotInstances": true, "RequestSpotFleet": true, "ModifyFleet": true, "ModifySpotFleetRequest": true,
}

// wholeLater reports a change that re-reads the whole unit, but merged
// within ChangeRereadWindow rather than on the next poll, when it names
// nothing the network read can fetch alone: a launch, and an interface
// event that does not add a way in (a create whose ID CloudTrail hides, a
// detach that names only its attachment, a delete, an address taken). At
// worst a finding they end clears late; none of them opens a path.
func wholeLater(change model.Change, unit model.Unit) bool {
	return unit.Service == "vpc" && (launchEvents[change.EventName] || interfaceEvent(change) && !opensPath[change.EventName] && !reassigns(change))
}

// opensPath are the interface events that can put an interface on the
// internet without naming a launch: one naming nothing usable reads the
// network whole on the next poll. A reassigned private address is one too
// (reassigns).
var opensPath = map[string]bool{
	"AttachNetworkInterface": true, "AssignIpv6Addresses": true, "AssociateAddress": true, "StartInstances": true, "ModifyNetworkInterfaceAttribute": true,
}

// keyEvents change what the key read lists: the key policy and the key's
// state. Grants (every encrypted volume a node attaches creates and retires
// one) change neither.
var keyEvents = map[string]bool{
	"CreateKey": true, "ReplicateKey": true, "PutKeyPolicy": true, "ScheduleKeyDeletion": true, "CancelKeyDeletion": true,
	"EnableKey": true, "DisableKey": true, "ImportKeyMaterial": true, "DeleteImportedKeyMaterial": true, "UpdatePrimaryRegion": true,
}

func keyEvent(name string) bool { return keyEvents[name] }

// wakes reports whether an event re-reads one unit service of the event's
// own API.
func wakes(service string, kind Kind, name string) bool {
	if churnEvents[name] {
		return false
	}
	if events, ok := unitEvents[service]; ok {
		return events(name)
	}
	if kind == KindPolicy {
		return policyEvent(name)
	}
	return true
}

// namedKinds are, by unit service, the resource kinds (the ARN's resource
// type) a re-read can fetch by ID: security groups, route tables and
// network interfaces and managed prefix lists of the network read (an
// instance's interfaces by the instance), network ACLs, keys, and any
// resource's tags by ARN.
var namedKinds = map[string]func(kind string) bool{
	"vpc": func(kind string) bool {
		return kind == "security-group" || kind == "route-table" || kind == "prefix-list" || interfaceKinds[kind] != ""
	},
	serviceNetworkACLs: func(kind string) bool { return kind == "network-acl" },
	serviceKMS:         func(kind string) bool { return kind == "key" },
	snapshot.TagService: func(string) bool {
		return true
	},
}

// arnKind is an ARN's resource type ("security-group" in
// arn:aws:ec2:eu-west-1:111122223333:security-group/sg-1), its Region and
// its account.
func arnKind(arn string) (kind, region, account string, ok bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[5] == "" {
		return "", "", "", false
	}
	kind, _, _ = strings.Cut(parts[5], "/")
	return kind, parts[3], parts[4], true
}

// namedFor lists the resources of change a re-read of unit can fetch by
// ID. ok is false when the change names nothing usable: no resource, one
// it could not resolve or that is masked, one in another Region or account,
// or one of a kind the unit can't fetch alone; or when it moves a subnet
// between route tables or network ACLs. The unit is then re-read whole.
func namedFor(change model.Change, unit model.Unit) ([]string, bool) {
	accepts := namedKinds[unit.Service]
	if unit.Service == "vpc" && interfaceEvent(change) {
		return interfacesNamed(change, unit)
	}
	if accepts == nil || len(change.Resources) == 0 || (len(change.Unresolved) > 0 || len(change.MaskedKeys) > 0) && !launchEvents[change.EventName] {
		return nil, false
	}
	if (unit.Service == "vpc" || unit.Service == serviceNetworkACLs) && associationEvent(change.EventName) {
		return nil, false
	}
	if unit.Service == "vpc" && launchEvents[change.EventName] {
		// A launch names the image, groups and subnet it used too; only
		// the instances it started are new.
		var instances []string
		for _, arn := range change.Resources {
			if kind, region, account, ok := arnKind(arn); ok && kind == "instance" && region == unit.Region && account == unit.Account {
				instances = append(instances, arn)
			}
		}
		return instances, len(instances) > 0
	}
	for _, arn := range change.Resources {
		kind, region, account, ok := arnKind(arn)
		if !ok || account != unit.Account || region != unit.Region || !accepts(kind) {
			return nil, false
		}
	}
	return change.Resources, true
}

// interfacesNamed lists what an interface event names that the network
// read fetches by ID: the interfaces, or, when it names no interface, the
// instances (a start, an address given to an instance). The subnet,
// groups and Elastic IP it names did not change, and a name that is not
// an ID of the shape AWS issues (hidden, an address) is not usable. ok is
// false when it names none of them: the unit is then read whole.
func interfacesNamed(change model.Change, unit model.Unit) ([]string, bool) {
	var interfaces, instances []string
	for _, arn := range change.Resources {
		kind, region, account, ok := arnKind(arn)
		if !ok || region != unit.Region || account != unit.Account || interfaceKinds[kind] == "" {
			continue
		}
		if ids := idsOf([]string{arn}, kind); len(ids) != 1 || !ec2IDShaped(ids[0], interfaceKinds[kind]) {
			continue
		}
		if kind == "instance" {
			instances = append(instances, arn)
		} else {
			interfaces = append(interfaces, arn)
		}
	}
	if len(interfaces) > 0 {
		return interfaces, true
	}
	return instances, len(instances) > 0
}

// associationEvent reports an event that moves a subnet onto a route table
// or a network ACL (or off one). It changes two records, the table the
// subnet leaves and the one it joins, and names at most one of them: a
// re-read of the named one alone would leave the subnet on both, and the
// exposure rules could judge it by the one it left.
func associationEvent(name string) bool {
	return strings.HasPrefix(name, "Associate") || strings.HasPrefix(name, "Disassociate") ||
		strings.HasPrefix(name, "Replace") && strings.HasSuffix(name, "Association")
}

// fetchable reports whether a re-read of unit can fetch the resource at arn
// by ID.
func fetchable(arn string, unit model.Unit) bool {
	accepts := namedKinds[unit.Service]
	kind, region, account, ok := arnKind(arn)
	return ok && accepts != nil && accepts(kind) && region == unit.Region && account == unit.Account
}

// staleItems is what changes made stale in one unit and its next run has
// not read yet: the resources a re-read can fetch by ID, or the whole unit.
type staleItems struct {
	named map[string]bool
	whole bool
	// later is a whole read that waits for ChangeRereadWindow (wholeLater),
	// due ChangeRereadWindow after laterSince, when it was first asked for.
	// Only a whole read clears it: re-reads of named resources before it
	// neither clear it nor push it back.
	later      bool
	laterSince time.Time
	// changes are the IDs of the changes that made the unit stale: a unit
	// that matches its items to changes itself (a rotating read) reads the
	// items they touched on this run, not only once they settle.
	changes map[string]bool
}

// readLater marks the whole unit stale at now, to read within
// ChangeRereadWindow of the first such change.
func (stale *staleItems) readLater(now time.Time) {
	if !stale.later {
		stale.later, stale.laterSince = true, now
	}
}

// laterDue reports whether the whole read that waits is due at now.
func (stale staleItems) laterDue(now time.Time) bool {
	return stale.later && now.Sub(stale.laterSince) >= ChangeRereadWindow
}

// urgent reports whether what is stale is read on the next poll of a unit
// a security rule reads: anything but a whole read that may wait.
func (stale staleItems) urgent() bool {
	return stale.whole || len(stale.named) > 0 || !stale.later
}

// drove notes the ID of a change that made the unit stale.
func (stale *staleItems) drove(id string) {
	if id == "" {
		return
	}
	if stale.changes == nil {
		stale.changes = map[string]bool{}
	}
	stale.changes[id] = true
}

// changeIDs lists the IDs of the changes that made the unit stale, sorted.
func (stale staleItems) changeIDs() []string {
	out := make([]string, 0, len(stale.changes))
	for id := range stale.changes {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// add marks a change's resources stale, or the whole unit when the change
// names nothing a re-read can fetch alone.
func (stale *staleItems) add(arns []string, ok bool) {
	if !ok {
		stale.whole = true
		return
	}
	if stale.named == nil {
		stale.named = map[string]bool{}
	}
	for _, arn := range arns {
		stale.named[arn] = true
	}
}

// targeted lists the resources a re-read fetches alone, sorted; nil when
// the whole unit is to be read.
func (stale staleItems) targeted() []string {
	if stale.whole || len(stale.named) == 0 {
		return nil
	}
	out := make([]string, 0, len(stale.named))
	for arn := range stale.named {
		out = append(out, arn)
	}
	sort.Strings(out)
	return out
}

// namedRead reads only the named resources of a unit, current being the
// unit's stored generation. asked holds the ARNs the answer is the whole
// truth for: one asked for and not in fresh was deleted. A read may answer
// for more than it was asked (the prefix lists a security group refers to,
// the interfaces of a named instance).
type namedRead func(ctx context.Context, c *call, arns []string, current snapshot.Generation) (fresh result, asked map[string]bool, err error)

// namedReaders are the units whose re-read can fetch named resources.
var namedReaders = map[string]namedRead{
	"vpc":               readNetworkNamed,
	serviceNetworkACLs:  readNetworkACLsNamed,
	serviceKMS:          readKeysNamed,
	snapshot.TagService: readTagsNamed,
}

// namedRun is the unit's run for a re-read of named resources: it reads
// them and merges them into the unit's stored generation, so the commit
// holds the whole unit. The commit lands only on the generation the merge
// was built on; when another replica committed in between, the fresh
// records are merged again on top of its generation (call.remerge,
// mergeOnto), never over a record that replica's run may have read later.
// Without a stored generation it reads the whole unit.
func (collector *Collector) namedRun(entry spec, arns []string) spec {
	read := namedReaders[entry.service]
	if read == nil || len(arns) == 0 {
		return entry
	}
	whole := entry.run
	entry.run = func(ctx context.Context, c *call) (result, error) {
		current, notSet, ok, err := collector.store.Current(ctx, c.unit)
		if err != nil || !ok {
			return whole(ctx, c)
		}
		fresh, asked, err := read(ctx, c, arns, current)
		if err != nil {
			return fresh, err
		}
		// The settings found not set are the stored read's: the re-read
		// asks about a few items only.
		c.notSetCount = notSet
		c.namedRead = len(arns)
		c.mergedOn = current.Seq
		c.remerge = func(ctx context.Context) (result, uint64, bool) {
			latest, notSet, ok, err := collector.store.Current(ctx, c.unit)
			if err != nil || !ok {
				return result{}, 0, false
			}
			c.notSetCount = notSet
			merged, held := mergeOnto(current, latest, fresh, asked)
			c.heldNamed = nil
			for _, arn := range held {
				// Each record the re-read can fetch by ID is read again on
				// the next poll: the named ones and those that came along
				// (an interface, a prefix list).
				if fetchable(arn, c.unit) {
					c.heldNamed = append(c.heldNamed, arn)
				}
			}
			return merged, latest.Seq, true
		}
		return mergeNamed(current, fresh, asked), nil
	}
	return entry
}

// mergeNamed is the stored generation with the asked resources (and their
// flags) replaced by the fresh read: one asked for and not in it was
// deleted. A fresh record replaces the stored one of the same ARN whether
// or not it was asked for, so the merge never holds one twice.
func mergeNamed(current snapshot.Generation, fresh result, asked map[string]bool) result {
	replaced := make(map[string]bool, len(asked)+len(fresh.resources))
	for arn := range asked {
		replaced[arn] = true
	}
	for _, resource := range fresh.resources {
		replaced[resource.ARN] = true
	}
	out := result{health: current.Health, gaps: append(append([]model.Gap(nil), current.DetailGaps...), fresh.gaps...)}
	for _, resource := range current.Resources {
		if !replaced[resource.ARN] {
			out.resources = append(out.resources, resource)
		}
	}
	out.resources = append(out.resources, fresh.resources...)
	for _, flag := range current.Flags {
		if !replaced[flag.Resource] {
			out.flags = append(out.flags, flag)
		}
	}
	out.flags = append(out.flags, fresh.flags...)
	return out
}

// mergeOnto merges fresh records, read after base was the stored
// generation, into latest, a generation another replica committed since. A
// record latest holds differently from base (read again, added or deleted
// by that replica's run) may have been read after the fresh one: latest's
// is kept, the fresh one dropped, and its ARN returned in held so it is
// read again on the next poll. Every other fresh record, and every
// deletion the re-read found, lands as in mergeNamed.
func mergeOnto(base, latest snapshot.Generation, fresh result, asked map[string]bool) (result, []string) {
	before, after := recordsByARN(base.Resources), recordsByARN(latest.Resources)
	moved := func(arn string) bool {
		old, had := before[arn]
		now, has := after[arn]
		return had != has || had && !reflect.DeepEqual(old, now)
	}
	keep := map[string]bool{}
	for arn := range asked {
		if moved(arn) {
			keep[arn] = true
		}
	}
	for _, resource := range fresh.resources {
		if moved(resource.ARN) {
			keep[resource.ARN] = true
		}
	}
	trimmed := result{gaps: fresh.gaps}
	for _, resource := range fresh.resources {
		if !keep[resource.ARN] {
			trimmed.resources = append(trimmed.resources, resource)
		}
	}
	for _, flag := range fresh.flags {
		if !keep[flag.Resource] {
			trimmed.flags = append(trimmed.flags, flag)
		}
	}
	left := make(map[string]bool, len(asked))
	for arn := range asked {
		if !keep[arn] {
			left[arn] = true
		}
	}
	held := make([]string, 0, len(keep))
	for arn := range keep {
		held = append(held, arn)
	}
	sort.Strings(held)
	return mergeNamed(latest, trimmed, left), held
}

// recordsByARN indexes resources by ARN.
func recordsByARN(resources []model.Resource) map[string]model.Resource {
	out := make(map[string]model.Resource, len(resources))
	for _, resource := range resources {
		out[resource.ARN] = resource
	}
	return out
}

// askedSet is arns as a set.
func askedSet(arns []string) map[string]bool {
	out := make(map[string]bool, len(arns))
	for _, arn := range arns {
		out[arn] = true
	}
	return out
}

// idsOf are the resource IDs (the part after the resource type) of the
// arns of one kind.
func idsOf(arns []string, kind string) []string {
	var out []string
	for _, arn := range arns {
		if got, _, _, ok := arnKind(arn); ok && got == kind {
			_, rest, _ := strings.Cut(strings.SplitN(arn, ":", 6)[5], "/")
			if rest != "" {
				out = append(out, rest)
			}
		}
	}
	return out
}

// chunks splits ids into batches of at most size, the most one filter or
// list parameter takes.
func chunks(ids []string, size int) [][]string {
	var out [][]string
	for len(ids) > 0 {
		end := min(size, len(ids))
		out = append(out, ids[:end])
		ids = ids[end:]
	}
	return out
}
