package mr

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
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
		return text + "You can merge past these rules with --bypass-rules; the bypass is recorded"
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
		where := fmt.Sprintf("  %s / %s", printable(result.RulesetName), ruleTypeName(result.RuleType))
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

// bypassedBy names who the API says merged, and says nothing when it names nobody.
func bypassedBy(by *code.MergeRequestActor) string {
	if by.GetId() == "" {
		return ""
	}
	return ", by " + reviewerName(by)
}

// bypassText is the block `depot mr view` prints for a merge request that was merged past unmet rules.
func bypassText(bypass *code.RuleBypass, by *code.MergeRequestActor) string {
	if len(bypass.GetRules()) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Rules: merged past unmet rules%s\n", bypassedBy(by))
	for _, rule := range bypass.Rules {
		fmt.Fprintf(&b, "  %s / %s\n", printable(rule.RulesetName), ruleTypeName(rule.RuleType))
	}
	return b.String()
}

// ruleTypeName prints a rule type. An API from before DEP-9590 names the review rule pull_request; this CLI says merge_request.
func ruleTypeName(name string) string {
	if name == "pull_request" {
		name = "merge_request"
	}
	return printable(name)
}
