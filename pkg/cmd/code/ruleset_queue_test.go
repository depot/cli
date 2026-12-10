package code

import (
	"strings"
	"testing"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"google.golang.org/protobuf/proto"
)

func storedQueue(s *rulesetAPI, i int) *code.MergeQueueRule {
	return findRule(s.rulesets[i].Rules, "merge_queue").GetMergeQueue()
}

// A new merge queue rule sends only the settings its flags name, so the API fills the rest with its defaults.
func TestRulesetQueueSettingsOnCreate(t *testing.T) {
	s := newRulesetAPI(t)
	out, err := ruleset(t, "create", "--name", "Defaults", "--require-merge-queue")
	want := "  merge_queue: method merge, every entry must pass, tests any number of entries at once, merges 1 or more entries together, waits 0 minutes before merging fewer, a required check may take 60 minutes\n"
	if err != nil || !strings.HasSuffix(out, want) || !proto.Equal(storedQueue(s, 0), &code.MergeQueueRule{}) {
		t.Fatalf("create with defaults: %q %v, stored %v", out, err, storedQueue(s, 0))
	}

	// A --queue flag requires the queue without --require-merge-queue.
	out, err = ruleset(t, "create", "--name", "Set", "--queue-merge-method", "squash", "--queue-max-entries-to-build", "5")
	sent := &code.MergeQueueRule{MergeMethod: code.MergeQueueRule_MERGE_METHOD_SQUASH, MaxEntriesToBuild: proto.Uint32(5)}
	if err != nil || !strings.Contains(out, "merge_queue: method squash, every entry must pass, tests up to 5 entries at once, merges 1 or more entries together,") || !proto.Equal(storedQueue(s, 1), sent) {
		t.Fatalf("create with two settings: %q %v, stored %v", out, err, storedQueue(s, 1))
	}

	out, err = ruleset(t, "create", "--name", "All", "--require-merge-queue", "--queue-merge-method", "rebase", "--queue-grouping-strategy", "headgreen",
		"--queue-max-entries-to-build", "0", "--queue-min-entries-to-merge", "2", "--queue-max-entries-to-merge", "10",
		"--queue-min-entries-to-merge-wait-minutes", "1", "--queue-check-response-timeout-minutes", "360", "--output", "json")
	sent = &code.MergeQueueRule{
		MergeMethod: code.MergeQueueRule_MERGE_METHOD_REBASE, GroupingStrategy: code.MergeQueueRule_GROUPING_STRATEGY_HEADGREEN,
		MaxEntriesToBuild: proto.Uint32(0), MinEntriesToMerge: proto.Uint32(2), MaxEntriesToMerge: proto.Uint32(10),
		MinEntriesToMergeWaitMinutes: proto.Uint32(1), CheckResponseTimeoutMinutes: proto.Uint32(360),
	}
	if err != nil || !proto.Equal(storedQueue(s, 2), sent) {
		t.Fatalf("create with every setting: %q %v, stored %v", out, err, storedQueue(s, 2))
	}
	for _, field := range []string{`"mergeMethod": "MERGE_METHOD_REBASE"`, `"groupingStrategy": "GROUPING_STRATEGY_HEADGREEN"`, `"maxEntriesToBuild": 0`, `"minEntriesToMerge": 2`,
		`"maxEntriesToMerge": 10`, `"minEntriesToMergeWaitMinutes": 1`, `"checkResponseTimeoutMinutes": 360`} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), field) {
			t.Fatalf("JSON does not hold %s:\n%s", field, out)
		}
	}
	out, err = ruleset(t, "view", "rs_3")
	want = "  merge_queue: method rebase, only the last entry of a group must pass, tests any number of entries at once, merges 2 to 10 entries together, waits 1 minute before merging fewer, a required check may take 360 minutes\n"
	if err != nil || !strings.HasSuffix(out, want) {
		t.Fatalf("view: %q %v", out, err)
	}
}

// An edit changes the one setting its flag names and sends every other one back as stored: the API reads a setting
// a save leaves out as its default.
func TestRulesetQueueEditKeepsTheOtherSettings(t *testing.T) {
	s := newRulesetAPI(t)
	stored := &code.MergeQueueRule{
		MergeMethod: code.MergeQueueRule_MERGE_METHOD_SQUASH, GroupingStrategy: code.MergeQueueRule_GROUPING_STRATEGY_HEADGREEN,
		MaxEntriesToBuild: proto.Uint32(5), MinEntriesToMerge: proto.Uint32(2), MaxEntriesToMerge: proto.Uint32(10),
		MinEntriesToMergeWaitMinutes: proto.Uint32(15), CheckResponseTimeoutMinutes: proto.Uint32(90),
	}
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "Queued", Rules: []*code.RulesetRule{
		presenceRules[1].make(), {Rule: &code.RulesetRule_MergeQueue{MergeQueue: proto.Clone(stored).(*code.MergeQueueRule)}},
	}}}

	want := proto.Clone(stored).(*code.MergeQueueRule)
	want.CheckResponseTimeoutMinutes = proto.Uint32(120)
	out, err := ruleset(t, "edit", "rs_1", "--queue-check-response-timeout-minutes", "120")
	if err != nil || !proto.Equal(storedQueue(s, 0), want) || len(s.rulesets[0].Rules) != 2 ||
		!strings.Contains(out, "merge_queue: method squash, only the last entry of a group must pass, tests up to 5 entries at once, merges 2 to 10 entries together, waits 15 minutes before merging fewer, a required check may take 120 minutes\n") {
		t.Fatalf("edit one setting: %q %v, stored %v", out, err, storedQueue(s, 0))
	}

	want.MergeMethod, want.GroupingStrategy = code.MergeQueueRule_MERGE_METHOD_MERGE, code.MergeQueueRule_GROUPING_STRATEGY_ALLGREEN
	if out, err = ruleset(t, "edit", "rs_1", "--queue-merge-method", "merge", "--queue-grouping-strategy", "allgreen", "--require-merge-queue"); err != nil || !proto.Equal(storedQueue(s, 0), want) {
		t.Fatalf("edit the method and strategy: %q %v, stored %v", out, err, storedQueue(s, 0))
	}
	// A flag for another rule leaves the queue's settings alone.
	if out, err = ruleset(t, "edit", "rs_1", "--block-force-push"); err != nil || !proto.Equal(storedQueue(s, 0), want) {
		t.Fatalf("edit another rule: %q %v, stored %v", out, err, storedQueue(s, 0))
	}

	// A --queue flag on a ruleset without the rule adds it, and names only that setting.
	s.rulesets = append(s.rulesets, &code.Ruleset{Id: "rs_2", RepositoryId: "repo1", Name: "Plain", Rules: []*code.RulesetRule{presenceRules[1].make()}})
	if out, err = ruleset(t, "edit", "rs_2", "--queue-min-entries-to-merge", "3"); err != nil || !proto.Equal(storedQueue(s, 1), &code.MergeQueueRule{MinEntriesToMerge: proto.Uint32(3)}) {
		t.Fatalf("edit adds the rule: %q %v, stored %v", out, err, storedQueue(s, 1))
	}
}

func TestRulesetQueueRefusesBadSettingsBeforeAnyCall(t *testing.T) {
	s := newRulesetAPI(t)
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "Queued", Rules: []*code.RulesetRule{presenceRules[4].make()}}}
	// Any call would fail the test with this code instead of the message wanted.
	s.refusal = 1
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--queue-max-entries-to-build", "101"}, "--queue-max-entries-to-build must be 0 to 100, not 101"},
		{[]string{"--queue-min-entries-to-merge", "101"}, "--queue-min-entries-to-merge must be 0 to 100, not 101"},
		{[]string{"--queue-max-entries-to-merge", "500"}, "--queue-max-entries-to-merge must be 0 to 100, not 500"},
		{[]string{"--queue-min-entries-to-merge-wait-minutes", "361"}, "--queue-min-entries-to-merge-wait-minutes must be 0 to 360, not 361"},
		{[]string{"--queue-check-response-timeout-minutes", "0"}, "--queue-check-response-timeout-minutes must be 1 to 360, not 0"},
		{[]string{"--queue-check-response-timeout-minutes", "361"}, "--queue-check-response-timeout-minutes must be 1 to 360, not 361"},
		{[]string{"--queue-max-entries-to-build", "-1"}, "invalid argument"},
		{[]string{"--queue-merge-method", "fast-forward"}, "--queue-merge-method must be merge, squash or rebase"},
		{[]string{"--queue-grouping-strategy", "ALLGREEN"}, "--queue-grouping-strategy must be allgreen or headgreen"},
		{[]string{"--queue-merge-method", "squash", "--require-merge-queue=false"}, "--require-merge-queue=false removes the merge queue rule"},
	} {
		for _, command := range [][]string{{"create", "--name", "Bad"}, {"edit", "rs_1"}} {
			out, err := ruleset(t, append(command, c.args...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) || s.writes != 0 {
				t.Fatalf("%s %v: %q %v, want %q", command[0], c.args, out, err, c.want)
			}
		}
	}
	if _, err := ruleset(t, "edit", "rs_1", "--queue-merge-method", "squash", "--remove-rule", "merge_queue"); err == nil || !strings.Contains(err.Error(), "--remove-rule merge_queue removes the merge queue rule") {
		t.Fatalf("remove with a setting: %v", err)
	}

	for _, command := range []string{"create", "edit"} {
		help, err := execute(t, "ruleset", command, "--help")
		for _, flag := range queueFlags() {
			if err != nil || !strings.Contains(help, "--"+flag+" ") {
				t.Fatalf("%s --help does not list --%s: %v", command, flag, err)
			}
		}
	}
}

// The fewest entries to merge together cannot exceed the most, checked against the stored one when a flag names only
// the other. No limit on the most, unset or 0, allows any fewest.
func TestRulesetQueueFewestCannotExceedMost(t *testing.T) {
	s := newRulesetAPI(t)
	queue := &code.MergeQueueRule{MinEntriesToMerge: proto.Uint32(4), MaxEntriesToMerge: proto.Uint32(8)}
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "Queued", Rules: []*code.RulesetRule{{Rule: &code.RulesetRule_MergeQueue{MergeQueue: queue}}}}}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"create", "--name", "Bad", "--queue-min-entries-to-merge", "5", "--queue-max-entries-to-merge", "4"}, "--queue-min-entries-to-merge is 5, which is more than --queue-max-entries-to-merge, 4"},
		{[]string{"edit", "rs_1", "--queue-min-entries-to-merge", "9"}, "--queue-min-entries-to-merge is 9, which is more than --queue-max-entries-to-merge, 8"},
		{[]string{"edit", "rs_1", "--queue-max-entries-to-merge", "3"}, "--queue-min-entries-to-merge is 4, which is more than --queue-max-entries-to-merge, 3"},
	} {
		if out, err := ruleset(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) || s.writes != 0 {
			t.Fatalf("%v: %q %v, want %q", c.args, out, err, c.want)
		}
	}
	for _, args := range [][]string{
		{"edit", "rs_1", "--queue-max-entries-to-merge", "0"},
		{"edit", "rs_1", "--queue-min-entries-to-merge", "50"},
		{"edit", "rs_1", "--queue-min-entries-to-merge", "6", "--queue-max-entries-to-merge", "6"},
		{"create", "--name", "Open", "--queue-min-entries-to-merge", "100"},
	} {
		if out, err := ruleset(t, args...); err != nil {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
}

func TestRulesetAllowsRebaseAndWarnsWhenTheQueueMethodIsNotAllowed(t *testing.T) {
	s := newRulesetAPI(t)
	out, err := ruleset(t, "create", "--name", "Rebased", "--allow-merge-method", "rebase", "--allow-merge-method", "squash", "--queue-merge-method", "rebase")
	methods := findRule(s.rulesets[0].Rules, "merge_request").GetMergeRequest().AllowedMergeMethods
	if err != nil || len(methods) != 2 || methods[0] != code.MergeRequestRule_MERGE_METHOD_REBASE || !strings.Contains(out, "allows rebase, allows squash\n") {
		t.Fatalf("allow rebase: %q %v, stored %v", out, err, methods)
	}
	if text := queueMethodBlocked(s.rulesets[0]); text != "" {
		t.Fatalf("warned about an allowed method: %q", text)
	}
	if _, err = ruleset(t, "edit", "rs_1", "--queue-merge-method", "merge"); err != nil {
		t.Fatal(err)
	}
	want := "this ruleset only allows rebase and squash, so it can block merges the merge queue makes with merge; allow it with --allow-merge-method or change --queue-merge-method"
	if text := queueMethodBlocked(s.rulesets[0]); text != want {
		t.Fatalf("warning: %q, want %q", text, want)
	}
	// A queue with no method set merges with a merge commit; a review rule that names no method allows every one.
	unset := &code.Ruleset{Rules: []*code.RulesetRule{presenceRules[4].make(), {Rule: &code.RulesetRule_MergeRequest{MergeRequest: &code.MergeRequestRule{AllowedMergeMethods: []code.MergeRequestRule_MergeMethod{code.MergeRequestRule_MERGE_METHOD_SQUASH}}}}}}
	if text := queueMethodBlocked(unset); !strings.Contains(text, "only allows squash, so it can block merges the merge queue makes with merge;") {
		t.Fatalf("warning for an unset method: %q", text)
	}
	// Rebase alone, without the merge queue that makes it, lets nothing merge.
	unset.Rules[1].GetMergeRequest().AllowedMergeMethods = []code.MergeRequestRule_MergeMethod{code.MergeRequestRule_MERGE_METHOD_REBASE}
	if text := queueMethodBlocked(&code.Ruleset{Rules: unset.Rules[1:]}); !strings.Contains(text, "only the merge queue merges with rebase, so no merge request can merge") {
		t.Fatalf("warning for rebase without the queue: %q", text)
	}
	if text := queueMethodBlocked(unset); !strings.Contains(text, "only allows rebase, so it can block merges the merge queue makes with merge;") {
		t.Fatalf("warning for rebase with a merge queue: %q", text)
	}
	unset.Rules[1].GetMergeRequest().AllowedMergeMethods = nil
	if text := queueMethodBlocked(unset); text != "" {
		t.Fatalf("warned where every method is allowed: %q", text)
	}

	writes := s.writes
	for _, args := range [][]string{{"--allow-merge-method", "fast-forward"}, {"--required-approvals", "11"}} {
		wants := map[string]string{"--allow-merge-method": "--allow-merge-method must be merge, squash or rebase", "--required-approvals": "--required-approvals must be 0 to 10, not 11"}
		if out, err := ruleset(t, append([]string{"edit", "rs_1"}, args...)...); err == nil || !strings.Contains(err.Error(), wants[args[0]]) || s.writes != writes {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if out, err := ruleset(t, "edit", "rs_1", "--required-approvals", "10"); err != nil {
		t.Fatalf("ten approvals: %q %v", out, err)
	}
}
