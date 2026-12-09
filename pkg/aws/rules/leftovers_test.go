package rules

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// volume is one detached volume record: size in GiB, created and (when
// detached is not negative) detached the given days before the view.
func volume(index int, region, creator string, sizeGiB int, encrypted bool, created, detached int) model.Resource {
	id := "vol-0" + strconv.Itoa(1000000+index)
	attributes := map[string]string{model.AttrSubject: model.ARN("aws", "ec2", region, rulestest.Account, "volume/"+id), model.AttrID: id,
		model.AttrSize: strconv.Itoa(sizeGiB), model.AttrEncrypted: map[bool]string{true: "yes", false: "no"}[encrypted],
		model.AttrCreatedAt: rulestest.Now.Add(-time.Duration(created) * 24 * time.Hour).Format(time.RFC3339)}
	if detached >= 0 {
		attributes[model.AttrDetachedAt] = rulestest.Now.Add(-time.Duration(detached) * 24 * time.Hour).Format(time.RFC3339)
	}
	if creator != "" {
		attributes[model.AttrCreatedBy] = creator
	}
	return model.Resource{ARN: attributes[model.AttrSubject] + "#available", Service: inputVolumes, Type: model.SettingType, Account: rulestest.Account,
		Region: region, Name: id, Attributes: attributes}
}

func volumeView(resources ...model.Resource) issues.ViewData {
	view := viewOf([]string{inputVolumes}, resources)
	view.Reads[issues.ReadKey{Service: inputVolumes, Region: otherRegion}] = issues.ReadOK
	return view
}

func clusterOwner(region, name string) string {
	return model.ARN("aws", "eks", region, rulestest.Account, "cluster/"+name)
}

// survey501 is the real account's leftovers: 501 detached Kubernetes
// volumes of one cluster, 22,372 GiB in all, gp3 and unencrypted, 207 of
// them older than 30 days and the youngest a few days old.
func survey501() []model.Resource {
	var out []model.Resource
	for index := range 501 {
		size := 44
		if index < 332 {
			size = 45
		}
		created := 8 + index%200
		if index < 2 {
			// Two detached this week: not yet leftovers.
			created = 3
		}
		out = append(out, volume(index, testRegion, "cluster:prod-eks", size, false, created, -1))
	}
	return out
}

func TestDetachedVolumes(t *testing.T) {
	rulestest.Run(t, detachedVolumes{}, []rulestest.Case{
		{Name: "the survey's 501 volumes, 22 TB, give one issue on their cluster", View: volumeView(survey501()...),
			Want:       []rulestest.Want{{Owner: clusterOwner(testRegion, "prod-eks"), Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "499 volumes left behind by cluster prod-eks"}},
			Assessment: issues.AssessComplete},
		{Name: "one issue per creator and Region", View: volumeView(
			volume(1, testRegion, "cluster:prod-eks", 100, false, 40, -1),
			volume(2, otherRegion, "cluster:prod-eks", 100, false, 40, -1),
			volume(3, testRegion, "kubernetes", 20, true, 40, -1),
			volume(4, testRegion, "", 8, false, 90, -1)),
			Want: []rulestest.Want{{Owner: clusterOwner(testRegion, "prod-eks"), Severity: issues.SeverityMedium, Region: testRegion},
				{Owner: clusterOwner(otherRegion, "prod-eks"), Severity: issues.SeverityMedium, Region: otherRegion},
				{Owner: "volumes/" + testRegion + "/kubernetes", Severity: issues.SeverityMedium, Region: testRegion},
				{Owner: "volumes/" + testRegion + "/untagged", Severity: issues.SeverityMedium, Region: testRegion, TitleHas: "attached to nothing"}}},
		{Name: "a volume created long ago but detached two days ago waits", View: volumeView(volume(1, testRegion, "cluster:prod-eks", 100, false, 300, 2))},
		{Name: "volumes available for under 7 days", View: volumeView(volume(1, testRegion, "cluster:prod-eks", 100, false, 6, -1))},
		{Name: "volumes not read", View: func() issues.ViewData {
			view := volumeView(volume(1, testRegion, "cluster:prod-eks", 100, false, 40, -1))
			return denied(view, inputVolumes, "DescribeVolumes")
		}(), Region: testRegion, Assessment: issues.AssessNotAssessed,
			Want: []rulestest.Want{{Owner: clusterOwner(testRegion, "prod-eks"), Severity: issues.SeverityMedium, Region: testRegion}}},
	})
	findings := detachedVolumes{}.Evaluate(issues.NewView(volumeView(survey501()...)))
	if len(findings) != 1 || len(findings[0].Material) != 1 || findings[0].Material["all_encrypted"] != "false" ||
		!evidenceHas(findings[0], "21.8 TiB") {
		t.Fatalf("survey volumes: %+v", findings)
	}
	requireAdd(t, detachedVolumes{}, denied(volumeView(), inputVolumes, "DescribeVolumes"), "ec2:DescribeVolumes")
}

// The issue shows the volumes' monthly cost from FinOps when Cost
// Optimization Hub has it, part of it when it has some, and says the cost
// is not known otherwise; the cost is never material.
func TestDetachedVolumesCost(t *testing.T) {
	volumes := []model.Resource{volume(1, testRegion, "cluster:prod-eks", 100, false, 40, -1), volume(2, testRegion, "cluster:prod-eks", 100, false, 40, -1)}
	for _, tc := range []struct {
		name    string
		savings map[string]int64
		want    string
	}{
		{"all priced", map[string]int64{"vol-01000001": 8_000_000, "vol-01000002": 7_600_000}, "Monthly cost: about US$16 (Cost Optimization Hub)"},
		{"some priced", map[string]int64{"vol-01000001": 8_000_000, "vol-0other": 1}, "Monthly cost: at least US$8 for 1 of the 2 volumes"},
		{"FinOps has none", map[string]int64{}, "Monthly cost: not known"},
		{"FinOps not read", nil, "Monthly cost: not known"},
		{"under a dollar", map[string]int64{"vol-01000001": 300_000, "vol-01000002": 100_000}, "Monthly cost: less than US$1 a month (Cost Optimization Hub)"},
		{"under a dollar for some", map[string]int64{"vol-01000001": 300_000}, "Monthly cost: less than US$1 a month for 1 of the 2 volumes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := volumeView(volumes...)
			view.Savings = tc.savings
			findings := detachedVolumes{}.Evaluate(issues.NewView(view))
			if len(findings) != 1 || !evidenceHas(findings[0], tc.want) {
				t.Fatalf("findings %+v; want evidence %q", findings, tc.want)
			}
			for key := range findings[0].Material {
				if key != "all_encrypted" {
					t.Fatalf("material %v carries %s", findings[0].Material, key)
				}
			}
		})
	}
}

// A volume's age comes from its detach time when the stored changes have
// it; otherwise from its creation time, and the evidence says so as
// assumed: a missing or failed changes read is never silent.
func TestDetachedVolumesDetachTimeEvidence(t *testing.T) {
	status := func(findings []issues.Finding, text string) issues.EvidenceStatus {
		for _, evidence := range findings[0].Evidence {
			if strings.Contains(evidence.Text, text) {
				return evidence.Status
			}
		}
		return ""
	}
	known := detachedVolumes{}.Evaluate(issues.NewView(volumeView(volume(1, testRegion, "cluster:prod-eks", 100, false, 300, 20),
		volume(2, testRegion, "cluster:prod-eks", 100, false, 300, 10))))
	if status(known, "detached on") != issues.EvidenceProven || status(known, "Detach time not known") != "" {
		t.Fatalf("detach times known: %+v", known[0].Evidence)
	}
	unknown := detachedVolumes{}.Evaluate(issues.NewView(volumeView(volume(1, testRegion, "cluster:prod-eks", 100, false, 300, -1),
		volume(2, testRegion, "cluster:prod-eks", 100, false, 300, 10))))
	if status(unknown, "judged by its creation time") != issues.EvidenceAssumed ||
		status(unknown, "Detach time not known for 1 of the 2 volumes") != issues.EvidenceAssumed {
		t.Fatalf("a detach time not known: %+v", unknown[0].Evidence)
	}
	for _, evidence := range unknown[0].Evidence {
		if strings.Contains(evidence.Text, "Detach time not known") && evidence.Reason != "detach time not known" {
			t.Fatalf("reason %q", evidence.Reason)
		}
	}
}

// A rejected leftover issue stays rejected while volumes come and go
// in any number, their sizes change and they age; it reopens when the
// volumes become all encrypted.
func TestDetachedVolumesMaterialStability(t *testing.T) {
	base := func(count int) []model.Resource {
		var out []model.Resource
		for index := range count {
			out = append(out, volume(index, testRegion, "cluster:prod-eks", 100, false, 30, -1))
		}
		return out
	}
	rulestest.MaterialStability(t, detachedVolumes{}, rulestest.Stability{
		View: volumeView(base(200)...),
		Volatile: func(cycle int, data *issues.ViewData) {
			data.Resources = data.Resources[:128+cycle%72]
			// FinOps prices them differently each refresh, or not at all.
			data.Savings = map[string]int64{}
			for index := range cycle % 40 {
				data.Savings[data.Resources[index].Attributes[model.AttrID]] = int64(5_000_000 + 1000*cycle)
			}
			for index := range data.Resources {
				data.Resources[index].Attributes[model.AttrSize] = strconv.Itoa(50 + cycle%30)
				data.Resources[index].Attributes[model.AttrCreatedAt] = rulestest.Now.Add(-time.Duration(10+cycle) * 24 * time.Hour).Format(time.RFC3339)
			}
		},
		Material: func(data *issues.ViewData) {
			for index := range data.Resources {
				data.Resources[index].Attributes[model.AttrEncrypted] = "yes"
			}
		},
	})
}
