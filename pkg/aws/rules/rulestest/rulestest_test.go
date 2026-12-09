package rulestest

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

const bucketARN = "arn:aws:s3:::docs-site"

// bucketRule finds a public bucket. Its material is who reaches the
// bucket; with countInMaterial it wrongly adds the object count too.
type bucketRule struct {
	countInMaterial bool
	transient       bool
	command         string
}

func (bucketRule) ID() string             { return "kit-public-bucket" }
func (bucketRule) Kind() issues.Kind      { return issues.KindSecurity }
func (bucketRule) Inputs() []issues.Input { return []issues.Input{{Service: "s3"}} }

func (rule bucketRule) Evaluate(view issues.View) []issues.Finding {
	var out []issues.Finding
	for _, resource := range view.Resources() {
		if resource.State != "public" {
			continue
		}
		material := issues.Material{"principals": resource.Tags["principals"]}
		if rule.countInMaterial {
			material["objects"] = resource.Tags["objects"]
		}
		step := issues.CommandStep("Block public access", "S3 > "+resource.Name+" > Permissions",
			"aws s3api put-public-access-block --bucket {} --public-access-block-configuration BlockPublicPolicy=true", resource.Name)
		if rule.command != "" {
			step.Command = rule.command
		}
		out = append(out, issues.Finding{Owner: resource.ARN, Region: resource.Region, Severity: issues.SeverityHigh,
			Title: "Bucket " + resource.Name + " is public (" + resource.Tags["objects"] + " objects)", Material: material,
			Steps: []issues.Step{step}})
	}
	return out
}

type transientBucket struct{ bucketRule }

// A target group's health is read on the health cadence.
func (transientBucket) Inputs() []issues.Input {
	return []issues.Input{{Service: "s3"}, {Service: "elbv2"}}
}
func (transientBucket) ConfirmInputs() []issues.Input { return []issues.Input{{Service: "elbv2"}} }

func bucketView(state string) issues.ViewData {
	return issues.ViewData{
		Reads: map[issues.ReadKey]issues.Read{{Service: "s3", Region: "eu-west-1"}: issues.ReadOK, {Service: "elbv2", Region: "eu-west-1"}: issues.ReadOK},
		Resources: []model.Resource{{ARN: bucketARN, Service: "s3", Type: "bucket", Account: Account, Region: "eu-west-1", Name: "docs-site",
			State: state, Tags: map[string]string{"principals": "*", "objects": "10"}}},
	}
}

func stability() Stability {
	return Stability{
		View:     bucketView("public"),
		Volatile: func(cycle int, data *issues.ViewData) { data.Resources[0].Tags["objects"] = strconv.Itoa(cycle) },
		Material: func(data *issues.ViewData) {
			data.Resources[0].Tags["principals"] = "*, arn:aws:iam::999900000000:root"
		},
	}
}

// failures records what a check reported instead of failing the test.
type failures struct {
	testing.TB
	lines []string
}

type stopped struct{}

func (f *failures) Helper() {}
func (f *failures) Errorf(format string, args ...any) {
	f.lines = append(f.lines, fmt.Sprintf(format, args...))
}
func (f *failures) Fatalf(format string, args ...any) {
	f.Errorf(format, args...)
	panic(stopped{})
}

// check runs fn against a recorder and returns what it reported.
func check(t *testing.T, fn func(tb testing.TB)) []string {
	t.Helper()
	recorder := &failures{TB: t}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if _, ok := recovered.(stopped); !ok {
					panic(recovered)
				}
			}
		}()
		fn(recorder)
	}()
	return recorder.lines
}

// A rule whose material leaves out volatile facts passes: 100 volatile
// cycles reopen nothing, and one material change reopens its issue once.
func TestMaterialStabilityPassesAStableRule(t *testing.T) {
	MaterialStability(t, bucketRule{}, stability())
	MaterialStability(t, transientBucket{}, stability())
}

// The check fails a rule that puts a volatile fact in its material: the
// rejected issue reopens on the volatile cycles.
func TestMaterialStabilityCatchesAVolatileFactInMaterial(t *testing.T) {
	lines := check(t, func(tb testing.TB) { MaterialStability(tb, bucketRule{countInMaterial: true}, stability()) })
	if len(lines) == 0 || !strings.Contains(lines[0], "volatile cycles reopened") {
		t.Fatalf("a volatile fact in material passed the check: %q", lines)
	}
}

// The check fails a rule whose material change does not reopen its
// rejected issue.
func TestMaterialStabilityCatchesAMaterialChangeThatDoesNotReopen(t *testing.T) {
	broken := stability()
	broken.Material = func(data *issues.ViewData) { data.Resources[0].Tags["objects"] = "11" }
	lines := check(t, func(tb testing.TB) { MaterialStability(tb, bucketRule{}, broken) })
	if len(lines) == 0 || !strings.Contains(lines[0], "reopened 0") {
		t.Fatalf("a change that is not material passed as one: %q", lines)
	}
}

// The table harness passes a correct table, and reports a missing finding,
// an unexpected one, a command the alerts can't show, and an assessment
// that is not what the case says.
func TestRunReportsWhatARuleOwes(t *testing.T) {
	denied := bucketView("public")
	denied.Reads = map[issues.ReadKey]issues.Read{{Service: "s3", Region: "eu-west-1"}: issues.ReadNotRead}
	Run(t, bucketRule{}, []Case{
		{Name: "public", View: bucketView("public"), Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh, Region: "eu-west-1", TitleHas: "docs-site"}}},
		{Name: "blocked", View: bucketView("blocked")},
		{Name: "s3 not read", View: denied, Region: "eu-west-1", Assessment: issues.AssessNotAssessed,
			Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh, Region: "eu-west-1"}}},
	})
	for name, tc := range map[string]struct {
		rule issues.Rule
		row  Case
		want string
	}{
		"missing finding":  {bucketRule{}, Case{Name: "x", View: bucketView("blocked"), Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh}}}, "no finding"},
		"unexpected":       {bucketRule{}, Case{Name: "x", View: bucketView("public")}, "unexpected"},
		"cut command":      {bucketRule{command: "aws s3 rm s3://docs\nsite"}, Case{Name: "x", View: bucketView("public"), Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh, Region: "eu-west-1"}}}, "can't be shown"},
		"redacted command": {bucketRule{command: "aws ec2 create-tags --resources 'vol-1' --tags Key=Owner,Value='team'"}, Case{Name: "x", View: bucketView("public"), Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh, Region: "eu-west-1"}}}, "secret redactor"},
		"file command":     {bucketRule{command: "aws s3api put-bucket-policy --bucket 'docs' --policy file:///tmp/p.json"}, Case{Name: "x", View: bucketView("public"), Want: []Want{{Owner: bucketARN, Severity: issues.SeverityHigh, Region: "eu-west-1"}}}, "secret redactor"},
		"wrong assessment": {bucketRule{}, Case{Name: "x", View: bucketView("blocked"), Assessment: issues.AssessNotAssessed}, "assessment complete"},
	} {
		t.Run(name, func(t *testing.T) {
			lines := check(t, func(tb testing.TB) { Run(tb, tc.rule, []Case{tc.row}) })
			if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), tc.want) {
				t.Fatalf("reported %q; want a line with %q", lines, tc.want)
			}
		})
	}
}

// inventoryConfirmed is a transient rule that confirms on the VPC
// inventory, read hours apart: it could never confirm a deploy blip.
type inventoryConfirmed struct{ bucketRule }

func (inventoryConfirmed) Inputs() []issues.Input {
	return []issues.Input{{Service: "s3"}, {Service: "vpc"}}
}
func (inventoryConfirmed) ConfirmInputs() []issues.Input { return []issues.Input{{Service: "vpc"}} }

// The table harness rejects a transient rule whose confirming inputs are
// read on the inventory cadence, and accepts one that confirms on health.
func TestRunRejectsInventoryConfirmation(t *testing.T) {
	lines := check(t, func(tb testing.TB) { Run(tb, inventoryConfirmed{}, nil) })
	if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), "confirm on health reads only") {
		t.Fatalf("an inventory-confirmed rule passed: %q", lines)
	}
	if lines := check(t, func(tb testing.TB) { Run(tb, transientBucket{}, nil) }); len(lines) != 0 {
		t.Fatalf("a health-confirmed rule was refused: %q", lines)
	}
}

// twoConfirming confirms on two health reads: a re-read of either would
// move the observation time.
type twoConfirming struct{ bucketRule }

func (twoConfirming) Inputs() []issues.Input {
	return []issues.Input{{Service: "s3"}, {Service: "elbv2"}, {Service: "ecs"}}
}
func (twoConfirming) ConfirmInputs() []issues.Input {
	return []issues.Input{{Service: "elbv2"}, {Service: "ecs"}}
}

// The table harness rejects a transient rule with more than one confirming
// input.
func TestRunRejectsTwoConfirmingInputs(t *testing.T) {
	lines := check(t, func(tb testing.TB) { Run(tb, twoConfirming{}, nil) })
	if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), "exactly one health read") {
		t.Fatalf("a rule with two confirming inputs passed: %q", lines)
	}
}
