// Package rules holds the AWS issue rules, one file per family
// (reliability, exposure, identity, leftovers, imported findings,
// activity). Each rule is a pure
// function over an issues.View: it never calls AWS and never writes.
//
// The rules reach the evaluator through Register, which the shared AWS
// mount calls, so the open-source and Enterprise servers run the same set.
// A rule never registers itself from init().
//
// Writing a rule:
//   - give it a stable lowercase ID; it is hashed into every issue ID, so
//     it never changes (a rename keeps the old ID through Registry.Alias);
//   - list every input it reads, so a read that was denied or capped
//     leaves it not assessed instead of clear;
//   - put in Finding.Material only the facts that would change the user's
//     answer; counts, sizes, last-used times and costs are volatile or
//     reduced to a band;
//   - build commands with issues.CommandStep, which shell-quotes every
//     value from AWS or a user;
//   - implement issues.Transient (ConfirmInputs: the health reads that show
//     the problem) when its findings come and go on their own during a
//     deploy;
//   - test it with rulestest.Run (a table of views) and
//     rulestest.MaterialStability.
package rules

import (
	"errors"
	"fmt"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

// All returns every rule the evaluator runs, in no particular order.
func All() []issues.Rule {
	var out []issues.Rule
	for _, family := range families {
		out = append(out, family()...)
	}
	return out
}

// families are the rule families: each family file's constructor is listed
// here, so the set is fixed at build time.
var families = []func() []issues.Rule{reliabilityRules, exposureRules, identityRules, leftoverRules, findingRules, activityRules}

// Register adds every rule to registry. A rule already registered under
// its ID is kept, so registering twice (a second mount in one process)
// changes nothing; a different rule under a taken ID is an error.
func Register(registry *issues.Registry) error {
	return register(registry, All())
}

func register(registry *issues.Registry, rules []issues.Rule) error {
	for _, rule := range rules {
		err := registry.Register(rule)
		if errors.Is(err, issues.ErrDuplicateRule) {
			if held, ok := registry.Lookup(rule.ID()); ok && fmt.Sprintf("%T", held) == fmt.Sprintf("%T", rule) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("aws rules: rule %s: %w", rule.ID(), err)
		}
	}
	return nil
}
