package mr

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

// ruleRefusal is a merge the repository's rules refused. It prints the unmet rules and keeps the API's error code.
type ruleRefusal struct {
	results *code.RuleResults
	cause   error
}

func (r *ruleRefusal) Unwrap() error { return r.cause }

func (r *ruleRefusal) Error() string {
	text := "merge refused by the rules of the destination branch; nothing was merged\n" + unmetText(r.results)
	if r.results.Outcome == code.RuleResults_OUTCOME_BYPASS {
		return text + "As an organization owner you can merge past these rules with --bypass-rules; the bypass is recorded"
	}
	return strings.TrimRight(text, "\n")
}

// asRuleRefusal returns err as a ruleRefusal when it carries rule results, and err itself otherwise.
func asRuleRefusal(err error) error {
	var failure *connect.Error
	if !errors.As(err, &failure) || failure.Code() != connect.CodeFailedPrecondition {
		return err
	}
	for _, detail := range failure.Details() {
		message, valueErr := detail.Value()
		if results, ok := message.(*code.RuleResults); valueErr == nil && ok {
			return &ruleRefusal{results: results, cause: err}
		}
	}
	return err
}

// unmetText lists each unmet requirement by ruleset and rule; the API's sentence says what is missing.
func unmetText(results *code.RuleResults) string {
	var b strings.Builder
	for _, result := range results.GetResults() {
		if result.Met {
			continue
		}
		where := fmt.Sprintf("  %s / %s", printable(result.RulesetName), printable(result.RuleType))
		if len(result.Unmet) == 0 {
			fmt.Fprintf(&b, "%s: unmet\n", where)
		}
		for _, unmet := range result.Unmet {
			what := printable(unmet.Message)
			if what == "" {
				what = strings.ReplaceAll(printable(unmet.Reason), "_", " ")
				if unmet.Context != "" {
					what += ": " + printable(unmet.Context)
				}
			}
			fmt.Fprintf(&b, "%s: %s\n", where, what)
		}
	}
	return b.String()
}

// rulesText is the rules block of `depot mr view`. It is empty when no active ruleset covers the destination branch,
// or the API sent no rule results.
func rulesText(results *code.RuleResults) string {
	if results == nil || !results.RulesApplied {
		return ""
	}
	switch results.Outcome {
	case code.RuleResults_OUTCOME_REFUSED:
		return "Rules: unmet, merging is refused\n" + unmetText(results)
	case code.RuleResults_OUTCOME_BYPASS:
		return "Rules: unmet, you can merge past them with `depot mr merge --bypass-rules`\n" + unmetText(results)
	case code.RuleResults_OUTCOME_ALLOWED:
		return "Rules: met\n"
	}
	// No outcome, or one this build does not know, is never called met.
	return "Rules: the API gave no answer this version of the CLI can read\n" + unmetText(results)
}

// bypassable reads the rules an owner is about to merge past, to print them once the merge is done.
// A failed read is not a failed merge: the merge decides.
func (o *options) bypassable(cmd *cobra.Command, lookup *code.GetMergeRequestRequest) *code.RuleResults {
	lookup.IncludeReadiness = true
	found, err := o.fetch(cmd, lookup)
	if err != nil || found.RuleResults.GetOutcome() != code.RuleResults_OUTCOME_BYPASS {
		return nil
	}
	return found.RuleResults
}
