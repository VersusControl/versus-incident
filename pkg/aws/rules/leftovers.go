package rules

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// The leftover family: what something created and left behind, still
// billed. One issue per creator, never per item: 501 volumes a cluster left
// are one question.
func leftoverRules() []issues.Rule { return []issues.Rule{detachedVolumes{}} }

// inputVolumes is the unit service that reads detached EBS volumes.
const inputVolumes = "ebs-volumes"

// volumeSettleAfter is how long a volume must stay detached before it is a
// leftover: a volume detached during a node replacement or a rollout is
// attached again within days.
const volumeSettleAfter = 7 * 24 * time.Hour

type detachedVolumes struct{}

func (detachedVolumes) ID() string             { return "detached-volumes" }
func (detachedVolumes) Kind() issues.Kind      { return issues.KindReliability }
func (detachedVolumes) Inputs() []issues.Input { return []issues.Input{{Service: inputVolumes}} }

// volumeGroup is the detached volumes of one creator in one Region.
type volumeGroup struct {
	region, creator     string
	count, encrypted    int
	gibibytes           int
	oldest              time.Time
	detachedFromChanges int
	// oldestDetached is set when the oldest volume's time is its detach
	// time from the stored changes, not its creation time.
	oldestDetached bool
	// priced counts the volumes FinOps has a saving for, and monthly
	// sums those savings in micros.
	priced  int
	monthly int64
}

// Evaluate finds EBS volumes that have been attached to nothing for 7 days
// or more (since their last detach in the stored changes, else since they
// were created), one medium issue per creator and Region: the Kubernetes
// cluster a kubernetes.io/cluster tag names, a CSI driver that names none,
// or the Region's untagged volumes. The monthly cost is the sum of the
// savings FinOps (Cost Optimization Hub) gives for deleting them, when it
// has them. Material is whether all are encrypted; the count, size, age
// and cost are volatile.
func (detachedVolumes) Evaluate(view issues.View) []issues.Finding {
	groups := map[string]*volumeGroup{}
	for _, record := range view.Resources() {
		if record.Type != model.SettingType || record.Service != inputVolumes {
			continue
		}
		since, fromChanges := availableSince(record)
		if since.IsZero() || view.AsOf().Sub(since) < volumeSettleAfter {
			continue
		}
		creator := record.Attributes[model.AttrCreatedBy]
		key := record.Region + "|" + creator
		group := groups[key]
		if group == nil {
			group = &volumeGroup{region: record.Region, creator: creator}
			groups[key] = group
		}
		group.count++
		size, _ := strconv.Atoi(record.Attributes[model.AttrSize])
		group.gibibytes += size
		if record.Attributes[model.AttrEncrypted] == "yes" {
			group.encrypted++
		}
		if fromChanges {
			group.detachedFromChanges++
		}
		if saving, ok := view.Saving(record.Attributes[model.AttrID]); ok {
			group.priced++
			group.monthly += saving
		}
		if group.oldest.IsZero() || since.Before(group.oldest) {
			group.oldest, group.oldestDetached = since, fromChanges
		}
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]issues.Finding, 0, len(keys))
	for _, key := range keys {
		out = append(out, groups[key].finding(view))
	}
	return out
}

// availableSince is when a volume was last detached, from the stored
// changes, or else when it was created.
func availableSince(record model.Resource) (time.Time, bool) {
	if at, err := time.Parse(time.RFC3339, record.Attributes[model.AttrDetachedAt]); err == nil {
		return at.UTC(), true
	}
	at, err := time.Parse(time.RFC3339, record.Attributes[model.AttrCreatedAt])
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), false
}

// size writes GiB as TiB above one TiB.
func size(gibibytes int) string {
	if gibibytes >= 1024 {
		return strconv.FormatFloat(float64(gibibytes)/1024, 'f', 1, 64) + " TiB"
	}
	return strconv.Itoa(gibibytes) + " GiB"
}

// costEvidence says what the volumes cost a month, from FinOps: all of
// them, some of them, or not known.
func (group *volumeGroup) costEvidence() issues.Evidence {
	switch {
	case group.priced == 0:
		return issues.Evidence{Text: "Monthly cost: not known; Cost Optimization Hub has no estimate for these volumes",
			Status: issues.EvidenceAssumed, Reason: "cost not known", Source: inputFinOps}
	case group.priced < group.count:
		amount := "at least " + dollars(group.monthly)
		if group.monthly < 1_000_000 {
			amount = "less than US$1 a month"
		}
		return issues.Evidence{Text: "Monthly cost: " + amount + " for " + strconv.Itoa(group.priced) + " of the " +
			strconv.Itoa(group.count) + " volumes (Cost Optimization Hub); the rest not known", Status: issues.EvidenceProven, Source: inputFinOps}
	}
	amount := "about " + dollars(group.monthly)
	if group.monthly < 1_000_000 {
		amount = "less than US$1 a month"
	}
	return issues.Evidence{Text: "Monthly cost: " + amount + " (Cost Optimization Hub)", Status: issues.EvidenceProven, Source: inputFinOps}
}

// inputFinOps names FinOps as an evidence source; it is no rule input, so
// a FinOps that is off never leaves the rule not assessed.
const inputFinOps = "finops"

// dollars writes micros as whole US dollars; callers say "less than US$1"
// below a dollar.
func dollars(micros int64) string {
	return "US$" + strconv.FormatInt((micros+500_000)/1_000_000, 10)
}

func (group *volumeGroup) finding(view issues.View) issues.Finding {
	cluster, named := strings.CutPrefix(group.creator, "cluster:")
	var owner, who, tagKey string
	switch {
	case named:
		owner = model.ARN(model.PartitionForRegion(group.region), "eks", group.region, view.Account(), "cluster/"+cluster)
		who, tagKey = "cluster "+cluster, model.ClusterTagKeyPrefix+cluster
	case group.creator == "kubernetes":
		owner, who, tagKey = "volumes/"+group.region+"/kubernetes", "a Kubernetes cluster that does not name itself", "ebs.csi.aws.com/cluster"
	default:
		owner, who = "volumes/"+group.region+"/untagged", ""
	}
	encryption := "not encrypted"
	allEncrypted := group.encrypted == group.count
	switch {
	case allEncrypted:
		encryption = "all encrypted"
	case group.encrypted > 0:
		encryption = strconv.Itoa(group.encrypted) + " of " + strconv.Itoa(group.count) + " encrypted"
	}
	title := plural(group.count, "volume") + " in " + group.region + " attached to nothing, " + size(group.gibibytes) + ", " + encryption
	if who != "" {
		title = plural(group.count, "volume") + " left behind by " + who + ", " + size(group.gibibytes) + ", " + encryption
	}
	oldest := issues.Evidence{Text: "The oldest has been attached to nothing since it was detached on " + date(group.oldest),
		Status: issues.EvidenceProven, Source: inputVolumes}
	if !group.oldestDetached {
		oldest = issues.Evidence{Text: "The oldest was created " + date(group.oldest) + "; it is judged by its creation time",
			Status: issues.EvidenceAssumed, Reason: "detach time not known", Source: inputVolumes}
	}
	evidence := []issues.Evidence{
		{Text: plural(group.count, "volume") + " in " + group.region + " with status available, " + size(group.gibibytes) + " in all",
			Status: issues.EvidenceProven, Source: inputVolumes},
		{Text: "Encryption: " + encryption, Status: issues.EvidenceProven, Source: inputVolumes},
		oldest,
		group.costEvidence(),
	}
	if unknown := group.count - group.detachedFromChanges; unknown > 0 {
		// No DetachVolume in the stored changes: never detached in their
		// window, or the changes could not be read in full.
		evidence = append(evidence, issues.Evidence{Text: "Detach time not known for " + strconv.Itoa(unknown) + " of the " + strconv.Itoa(group.count) +
			" volumes: their age is from when they were created", Status: issues.EvidenceAssumed, Reason: "detach time not known", Source: inputVolumes})
	}
	if who != "" {
		evidence = append(evidence, issues.Evidence{Text: "Their tags name " + who, Status: issues.EvidenceProven, Source: inputVolumes})
	}
	list := issues.CommandStep("List the volumes", "EC2 › Elastic Block Store › Volumes (filter: Volume state = Available)",
		"aws ec2 describe-volumes --region {} --filters Name=status,Values=available --query 'Volumes[].[VolumeId,Size,CreateTime]' --output text",
		group.region)
	if tagKey != "" {
		list = issues.CommandStep("List the volumes", "EC2 › Elastic Block Store › Volumes (filter: Volume state = Available, tag key "+tagKey+")",
			"aws ec2 describe-volumes --region {} --filters Name=status,Values=available Name=tag-key,Values={} --query 'Volumes[].[VolumeId,Size,CreateTime]' --output text",
			group.region, tagKey)
	}
	return issues.Finding{
		Owner: owner, Region: group.region, Severity: issues.SeverityMedium, Title: title, Evidence: evidence,
		Steps: []issues.Step{list, {Text: "Snapshot any volume whose data may still be needed, then delete the volumes; " +
			"for Kubernetes, set the storage class's reclaim policy so deleted claims delete their volumes"}},
		// The owner names the creator and Region; growth alone never reopens a
		// rejected issue: the reviewer's optional review date covers that.
		Material: issues.Material{"all_encrypted": strconv.FormatBool(allEncrypted)},
	}
}
