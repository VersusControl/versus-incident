package issues

import (
	"strings"
	"testing"
)

// One helper quotes every value: it single-quotes, writes a quote inside a
// value as '\”, and refuses a value with a control, line-break or hidden
// format character.
func TestShellQuote(t *testing.T) {
	for value, want := range map[string]string{
		"docs-site": "'docs-site'", "it's": `'it'\''s'`, "$(id); `id`": "'$(id); `id`'", "": "''", "a  b": "'a  b'",
	} {
		if got, ok := ShellQuote(value); !ok || got != want {
			t.Errorf("ShellQuote(%q) = %q, %v; want %q", value, got, ok, want)
		}
	}
	for _, value := range []string{"line\nbreak", "tab\tname", "nul\x00", "bidi‮exe", "zero​width", "\xff"} {
		if got, ok := ShellQuote(value); ok {
			t.Errorf("ShellQuote(%q) = %q; want it refused", value, got)
		}
	}
}

// A step quotes each value into its slot; a value it can't quote, or a
// command over the budget, leaves the console path and no command, never a
// cut one; a format whose slots don't match its values panics.
func TestCommandStep(t *testing.T) {
	step := CommandStep("Delete the volume", "EC2 > Volumes", "aws ec2 delete-volume --volume-id {} --region {}", "vol-1", "eu-west-1")
	if step.Command != "aws ec2 delete-volume --volume-id 'vol-1' --region 'eu-west-1'" || step.Console != "EC2 > Volumes" {
		t.Fatalf("step = %+v", step)
	}
	if step := CommandStep("x", "Console", "echo {}", "a\nb"); step.Command != "" || step.Console != "Console" {
		t.Fatalf("a value with a line break = %+v; want the console path only", step)
	}
	if step := CommandStep("x", "Console", "echo {}", strings.Repeat("a", MaxCommandBytes)); step.Command != "" {
		t.Fatalf("an over-budget command was kept: %d bytes", len(step.Command))
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a format with the wrong number of slots did not panic")
		}
	}()
	CommandStep("x", "", "echo {} {}", "one")
}

// A command the secret redactor would change is dropped when the issue is
// stored, never stored changed; the console path stays.
func TestRecordDropsACommandTheRedactorWouldChange(t *testing.T) {
	for _, step := range []Step{
		CommandStep("Tag the volume", "EC2 > Volumes", "aws ec2 create-tags --resources {} --tags Key=Owner,Value={}", "vol-1", "team"),
		CommandStep("Set the policy", "S3 > Buckets", "aws s3api put-bucket-policy --bucket {} --policy file:///tmp/policy.json", "docs"),
	} {
		if step.Command == "" {
			t.Fatalf("the step built no command: %+v", step)
		}
		issue := queueIssue(1, SeverityHigh, StateOpen)
		issue.Steps = []Step{step}
		record, err := Record(issue)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := FromRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.Steps[0]; got.Command != "" || got.Console != step.Console {
			t.Fatalf("stored %+v; want the command dropped and the console path %q", got, step.Console)
		}
	}
	kept := CommandStep("Block public access", "S3", "aws s3api put-public-access-block --bucket {}", "docs")
	issue := queueIssue(2, SeverityHigh, StateOpen)
	issue.Steps = []Step{kept}
	record, _ := Record(issue)
	if stored, _ := FromRecord(record); stored.Steps[0].Command != kept.Command {
		t.Fatalf("a command the redactor leaves alone was changed: %q", stored.Steps[0].Command)
	}
}
