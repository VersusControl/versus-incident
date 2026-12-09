package rules

import (
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/rules/rulestest"
)

// detachedFor is a cluster volume detached the given time before the view.
func detachedFor(index int, ago time.Duration) model.Resource {
	record := volume(index, testRegion, "cluster:prod-eks", 100, true, 300, 0)
	record.Attributes[model.AttrDetachedAt] = rulestest.Now.Add(-ago).Format(time.RFC3339)
	return record
}

// The 7-day settle time at its edge, and what is not a detached volume: an
// inventory record of an attached volume never counts.
func TestDetachedVolumesSettleEdge(t *testing.T) {
	owner := []rulestest.Want{{Owner: clusterOwner(testRegion, "prod-eks"), Severity: issues.SeverityMedium, Region: testRegion}}
	attached := model.Resource{ARN: model.ARN("aws", "ec2", testRegion, rulestest.Account, "volume/vol-0attached"), Service: "ec2", Type: "volume",
		Account: rulestest.Account, Region: testRegion, Name: "vol-0attached",
		Attributes: map[string]string{model.AttrID: "vol-0attached", model.AttrSize: "500", model.AttrCreatedAt: rulestest.Now.Add(-400 * aDay).Format(time.RFC3339),
			model.AttrCreatedBy: "cluster:prod-eks"}}
	rulestest.Run(t, detachedVolumes{}, []rulestest.Case{
		{Name: "detached 6 days 23 hours ago", View: volumeView(detachedFor(1, 6*aDay+23*time.Hour))},
		{Name: "detached exactly 7 days ago", View: volumeView(detachedFor(1, 7*aDay)), Want: owner},
		{Name: "created 6 days 23 hours ago, detach time not known", View: func() issues.ViewData {
			record := volume(1, testRegion, "cluster:prod-eks", 100, true, 0, -1)
			record.Attributes[model.AttrCreatedAt] = rulestest.Now.Add(-(6*aDay + 23*time.Hour)).Format(time.RFC3339)
			return volumeView(record)
		}()},
		{Name: "an attached volume of the inventory", View: volumeView(attached)},
		{Name: "a detached volume with no time at all is not judged", View: func() issues.ViewData {
			record := volume(1, testRegion, "", 100, true, 300, -1)
			delete(record.Attributes, model.AttrCreatedAt)
			return volumeView(record)
		}()},
	})
	// Only the volume past 7 days is counted on the issue.
	findings := detachedVolumes{}.Evaluate(issues.NewView(volumeView(detachedFor(1, 10*aDay), detachedFor(2, 6*aDay+23*time.Hour))))
	if len(findings) != 1 || !evidenceHas(findings[0], "1 volume in "+testRegion+" with status available, 100 GiB") {
		t.Fatalf("one settled, one not: %+v", findings)
	}
}

// A rejected leftover issue stays rejected while a cluster's leftovers
// hover around a power of two: 128 one day, 127 the next. A count that
// drops back is no new material; the volumes becoming all encrypted is.
func TestDetachedVolumesStayRejectedAroundABandEdge(t *testing.T) {
	volumes := func(count int, encrypted bool) []model.Resource {
		var out []model.Resource
		for index := range count {
			out = append(out, volume(index, testRegion, "cluster:prod-eks", 100, encrypted, 30, -1))
		}
		return out
	}
	rulestest.MaterialStability(t, detachedVolumes{}, rulestest.Stability{
		View:     volumeView(volumes(128, false)...),
		Volatile: func(cycle int, data *issues.ViewData) { data.Resources = data.Resources[:128-cycle%2] },
		Material: func(data *issues.ViewData) { data.Resources = volumeView(volumes(128, true)...).Resources },
	})
}
