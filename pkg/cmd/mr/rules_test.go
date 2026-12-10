package mr

import (
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func unmetRules(outcome code.RuleResults_Outcome) *code.RuleResults {
	return &code.RuleResults{Outcome: outcome, RulesApplied: true, Results: []*code.RuleResult{
		{RulesetId: "rs_1", RulesetName: "Protect\x1b main", RuleType: "required_status_checks", Unmet: []*code.UnmetRequirement{
			{Reason: "check_failed", Message: `Ruleset "Protect main" requires check "CI", which failed`, Context: "CI"},
			{Reason: "check_missing", Context: "Build"},
		}},
		{RulesetId: "rs_1", RulesetName: "Protect main", RuleType: "pull_request", Unmet: []*code.UnmetRequirement{{Reason: "approvals_short", Message: "1 of 2 approvals", Required: 2, Actual: 1}}},
		{RulesetId: "rs_1", RulesetName: "Protect main", RuleType: "non_fast_forward", Met: true},
	}}
}

const unmetLines = "  Protect  main / required_status_checks: Ruleset \"Protect main\" requires check \"CI\", which failed\n" +
	"  Protect  main / required_status_checks: check missing: Build\n" +
	"  Protect main / merge_request: 1 of 2 approvals\n"

// rulesServer refuses every merge with the rule results in outcome, unless the request asks to bypass a bypassable one.
func rulesServer(t *testing.T, head string, outcome *code.RuleResults_Outcome) *[]*code.MergeMergeRequestWithMethodRequest {
	t.Helper()
	mux := apiServer(t)
	refusal := func() error {
		err := connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("rules unmet"))
		detail, detailErr := connect.NewErrorDetail(unmetRules(*outcome))
		if detailErr != nil {
			t.Fatal(detailErr)
		}
		err.AddDetail(detail)
		return err
	}
	merged := fixture(head)
	merged.State, merged.MergeCommitOid = code.MergeRequest_STATE_MERGED, strings.Repeat("c", 40)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(req *code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		res := &code.GetMergeRequestResponse{MergeRequest: fixture(head)}
		if req.IncludeReadiness && *outcome != code.RuleResults_OUTCOME_UNSPECIFIED {
			res.RuleResults = unmetRules(*outcome)
		}
		return res, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestServiceMergeMergeRequestProcedure, func(*code.MergeMergeRequestRequest) (*code.MergeMergeRequestResponse, error) {
		if *outcome == code.RuleResults_OUTCOME_UNSPECIFIED || *outcome == code.RuleResults_OUTCOME_ALLOWED {
			return &code.MergeMergeRequestResponse{MergeRequest: merged}, nil
		}
		return nil, refusal()
	})
	var withMethod []*code.MergeMergeRequestWithMethodRequest
	rpc(t, mux, codev1beta2connect.MergeRequestServiceMergeMergeRequestWithMethodProcedure, func(req *code.MergeMergeRequestWithMethodRequest) (*code.MergeMergeRequestWithMethodResponse, error) {
		withMethod = append(withMethod, req)
		if *outcome == code.RuleResults_OUTCOME_REFUSED || (*outcome == code.RuleResults_OUTCOME_BYPASS && !req.BypassRules) {
			return nil, refusal()
		}
		return &code.MergeMergeRequestWithMethodResponse{MergeRequest: merged, RulesBypassed: *outcome == code.RuleResults_OUTCOME_BYPASS && req.BypassRules}, nil
	})
	return &withMethod
}

func TestMergeRefusedByRulesNamesEachUnmetRule(t *testing.T) {
	head := checkout(t)
	outcome := code.RuleResults_OUTCOME_REFUSED
	rulesServer(t, head, &outcome)
	for _, args := range [][]string{{"merge"}, {"merge", "--squash"}, {"merge", "--bypass-rules"}} {
		out, err := execute(t, args...)
		want := "merge refused by the rules of the destination branch; nothing was merged\n" + strings.TrimRight(unmetLines, "\n")
		if out != "" || connect.CodeOf(err) != connect.CodeFailedPrecondition || err.Error() != want {
			t.Fatalf("%v: %q\n%v\nwant:\n%s", args, out, err, want)
		}
	}
}

func TestMergeAnOwnerBypassesRulesOnlyWhenAsked(t *testing.T) {
	head := checkout(t)
	outcome := code.RuleResults_OUTCOME_BYPASS
	calls := rulesServer(t, head, &outcome)
	out, err := execute(t, "merge")
	if out != "" || err == nil || !strings.HasSuffix(err.Error(), unmetLines+"You can merge past these rules with --bypass-rules; the bypass is recorded") {
		t.Fatalf("%q %v", out, err)
	}
	out, err = execute(t, "merge", "--bypass-rules")
	want := "Merged mr_1: " + strings.Repeat("c", 40) + "\n" + linkLine("mr_1") + "Merged past unmet rules; the bypass is recorded. `depot mr view --id mr_1` lists the rules\n"
	if err != nil || out != want || len(*calls) != 1 || !(*calls)[0].BypassRules || (*calls)[0].GetExpectedHeadOid() != head {
		t.Fatalf("%q %v %v", out, err, *calls)
	}
	if out, err = execute(t, "merge", "--bypass-rules", "--json"); err != nil || !strings.Contains(out, `"rulesBypassed"`) || !strings.Contains(out, `"mergeCommitOid"`) {
		t.Fatalf("%q %v", out, err)
	}
	// With nothing unmet, or an API without rulesets, --bypass-rules merges and claims no bypass.
	for _, outcome = range []code.RuleResults_Outcome{code.RuleResults_OUTCOME_ALLOWED, code.RuleResults_OUTCOME_UNSPECIFIED} {
		if out, err = execute(t, "merge", "--bypass-rules"); err != nil || out != "Merged mr_1: "+strings.Repeat("c", 40)+"\n"+linkLine("mr_1") {
			t.Fatalf("%s: %q %v", outcome, out, err)
		}
	}
}

func TestViewShowsWhatTheRulesSay(t *testing.T) {
	head := checkout(t)
	outcome := code.RuleResults_OUTCOME_UNSPECIFIED
	rulesServer(t, head, &outcome)
	before := "mr_1: Test change\nState: open\nHead: feature (" + head + ")\nBase: main\n" + linkLine("mr_1")
	for _, c := range []struct {
		outcome code.RuleResults_Outcome
		want    string
	}{
		{code.RuleResults_OUTCOME_UNSPECIFIED, ""},
		{code.RuleResults_OUTCOME_ALLOWED, "Rules: met\n"},
		{code.RuleResults_OUTCOME_REFUSED, "Rules: unmet, merging is refused\n" + unmetLines},
		{code.RuleResults_OUTCOME_BYPASS, "Rules: unmet, you can merge past them with `depot mr merge --bypass-rules`\n" + unmetLines},
	} {
		outcome = c.outcome
		if out, err := execute(t, "view"); err != nil || out != before+c.want+"\nDescription\n" {
			t.Fatalf("%s: %q %v", c.outcome, out, err)
		}
	}
	bypass := &code.RuleBypass{Rules: []*code.RuleBypass_Rule{{RulesetId: "rs_1", RulesetName: "Protect main", RuleType: "pull_request"}}}
	// The line names whoever the API says merged: a person, an agent or a token, and nobody when it names nobody.
	for _, c := range []struct {
		by   *code.MergeRequestActor
		want string
	}{
		{nil, ""},
		{&code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "user_1", DisplayName: "Ada"}, ", by Ada (user user_1)"},
		{&code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_AGENT, Id: "agent_1"}, ", by agent agent_1"},
		{&code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_AGENT, Id: "member:user_1", OnBehalfOf: &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "user_1"}}, ", by agent member:user_1, for user user_1"},
		{&code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_ORGANIZATION_TOKEN, Id: "token_1"}, ", by organization token token_1"},
	} {
		if text := bypassText(bypass, c.by); text != "Rules: merged past unmet rules"+c.want+"\n  Protect main / merge_request\n" {
			t.Fatalf("%q", text)
		}
	}
	if bypassText(nil, nil) != "" {
		t.Fatal("a merge request merged without a bypass prints no bypass")
	}
	later := unmetRules(code.RuleResults_Outcome(9))
	if text := rulesText(later); text != "Rules: the API gave no answer this version of the CLI can read\n"+unmetLines {
		t.Fatalf("an outcome this build does not know printed %q", text)
	}
	if text := rulesText(&code.RuleResults{Outcome: code.RuleResults_OUTCOME_ALLOWED}); text != "" {
		t.Fatalf("a branch no ruleset covers printed %q", text)
	}
}

// The API names the review rule pull_request before DEP-9590 and merge_request after; both print as merge_request.
func TestRuleTypePrintsTheReviewRuleUnderOneName(t *testing.T) {
	for typed, want := range map[string]string{"pull_request": "merge_request", "merge_request": "merge_request", "deletion": "deletion", "a\x1bb": "a b"} {
		if got := ruleTypeName(typed); got != want {
			t.Fatalf("%q printed as %q, want %q", typed, got, want)
		}
		results := &code.RuleResults{Outcome: code.RuleResults_OUTCOME_REFUSED, RulesApplied: true, Results: []*code.RuleResult{{RulesetName: "Protect main", RuleType: typed, Unmet: []*code.UnmetRequirement{{Message: "short"}}}}}
		if text := unmetText(results); !strings.Contains(text, "  Protect main / "+want+": short\n") {
			t.Fatalf("%q: %q", typed, text)
		}
	}
}
