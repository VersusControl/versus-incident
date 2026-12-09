package rules

import (
	"errors"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

type fakeRule struct{ id string }

func (rule fakeRule) ID() string                       { return rule.id }
func (fakeRule) Kind() issues.Kind                     { return issues.KindReliability }
func (fakeRule) Inputs() []issues.Input                { return []issues.Input{{Service: "elbv2"}} }
func (fakeRule) Evaluate(issues.View) []issues.Finding { return nil }

type otherRule struct{ fakeRule }

// Registering the same rules twice, as a second mount in one process does,
// changes nothing; a different rule under a taken ID is refused.
func TestRegisterIsIdempotent(t *testing.T) {
	registry := issues.NewRegistry()
	set := []issues.Rule{fakeRule{id: "target-group-unhealthy"}}
	for range 2 {
		if err := register(registry, set); err != nil {
			t.Fatal(err)
		}
	}
	if ids := registry.IDs(); len(ids) != 1 {
		t.Fatalf("registered %v; want one rule", ids)
	}
	if err := register(registry, []issues.Rule{otherRule{fakeRule{id: "target-group-unhealthy"}}}); !errors.Is(err, issues.ErrDuplicateRule) {
		t.Fatalf("a different rule under a taken ID = %v; want a duplicate error", err)
	}
	if err := Register(issues.NewRegistry()); err != nil {
		t.Fatalf("the shipped rules do not register: %v", err)
	}
}

// Every shipped rule has a valid, unique ID and a kind, and names its
// inputs, so a read that was not made leaves it not assessed.
func TestShippedRulesAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, rule := range All() {
		if seen[rule.ID()] {
			t.Errorf("rule ID %s is used twice", rule.ID())
		}
		seen[rule.ID()] = true
		if len(rule.Inputs()) == 0 {
			t.Errorf("rule %s names no inputs", rule.ID())
		}
	}
}

// Every input a shipped rule reads has words of its own, so the Issues
// page's "needs ..." line never falls back to the unit's ID.
func TestShippedRuleInputsHaveWords(t *testing.T) {
	for _, rule := range All() {
		for _, input := range rule.Inputs() {
			if issues.InputName(input.Service) == "the "+input.Service+" read" {
				t.Errorf("rule %s reads %s, which has no words in the issues input names", rule.ID(), input.Service)
			}
		}
	}
}

// Every unit a security rule reads is re-read on every poll whose changes
// name it, never held in a merged re-read: a second change to a security
// group, a bucket policy or a function reaches the rule within one poll.
// Units only reliability rules read (volumes) and tags are merged.
func TestSecurityRuleInputsAreNeverMerged(t *testing.T) {
	for _, rule := range All() {
		if rule.Kind() != issues.KindSecurity {
			continue
		}
		for _, input := range rule.Inputs() {
			if !collect.FeedsSecurityRules(input.Service) {
				t.Errorf("rule %s reads %s, which a merged re-read could hold back", rule.ID(), input.Service)
			}
		}
	}
	for _, service := range []string{"tagging", "ebs-volumes", "sqs", "dynamodb"} {
		if collect.FeedsSecurityRules(service) {
			t.Errorf("%s feeds no security rule; its changes may be merged", service)
		}
	}
}
