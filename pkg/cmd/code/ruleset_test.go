package code

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// rulesetAPI is a ruleset service holding one repository's rulesets; refusal, when set, fails every call.
type rulesetAPI struct {
	warnings []*code.RulesetWarning
	rulesets []*code.Ruleset
	writes   int
	refusal  connect.Code
	older    bool
	total    uint32
	tried    *code.RulesetConditions_RefName
	// noReported is an organization without reported checks: a save naming one is refused as the API words it.
	noReported bool
	// options is an API that stores the approval options: unset ones default on create and are kept on update.
	options bool
	// sent is the review rule as the last save sent it.
	sent *code.MergeRequestRule
	// confirm is the push confirmation as the last save sent it: "unsent", "true" or "false".
	confirm string
}

// storeConfirmation stores the push confirmation as the API does: with the owners' bypass, on unless a save or the
// stored ruleset turned it off.
func (s *rulesetAPI) storeConfirmation(saved, before *code.Ruleset) {
	s.confirm = "unsent"
	if saved.RequirePushBypassConfirmation != nil {
		s.confirm = fmt.Sprint(saved.GetRequirePushBypassConfirmation())
	}
	if !s.options {
		saved.RequirePushBypassConfirmation = nil
		return
	}
	if saved.RequirePushBypassConfirmation == nil && before != nil {
		saved.RequirePushBypassConfirmation = before.RequirePushBypassConfirmation
	}
	if saved.RequirePushBypassConfirmation == nil || len(saved.BypassActors) == 0 {
		saved.RequirePushBypassConfirmation = proto.Bool(true)
	}
}

// storeOptions fills the approval options a save left out, from the stored rule or with the defaults of a new one.
func (s *rulesetAPI) storeOptions(saved, before *code.Ruleset) {
	s.storeConfirmation(saved, before)
	rule := findRule(saved.Rules, "merge_request").GetMergeRequest()
	s.sent = proto.Clone(rule).(*code.MergeRequestRule)
	if !s.options || rule == nil {
		return
	}
	old := findRule(before.GetRules(), "merge_request").GetMergeRequest()
	if rule.AuthorCanApprove == nil {
		rule.AuthorCanApprove = proto.Bool(old.GetAuthorCanApprove())
	}
	if rule.RequiredApprovalsFromPeople == nil {
		rule.RequiredApprovalsFromPeople = proto.Uint32(old.GetRequiredApprovalsFromPeople())
	}
	if rule.AgentsCanApprove == nil {
		rule.AgentsCanApprove = proto.Bool(old.GetAgentsCanApprove())
	}
	if rule.AppsCanApprove == nil {
		rule.AppsCanApprove = proto.Bool(old.GetAppsCanApprove())
	}
}

func handle[Req, Resp any](t *testing.T, mux *http.ServeMux, s *rulesetAPI, path string, fn func(*Req) (*Resp, error)) {
	t.Helper()
	mux.Handle(path, connect.NewUnaryHandler(path, func(_ context.Context, req *connect.Request[Req]) (*connect.Response[Resp], error) {
		if req.Header().Get("Authorization") != "Bearer test-token" || req.Header().Get("X-Depot-Org") != "test-org" {
			t.Error("incorrect auth scope")
		}
		if s.refusal != 0 {
			return nil, connect.NewError(s.refusal, fmt.Errorf("refused"))
		}
		res, err := fn(req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(res), nil
	}))
}

func (s *rulesetAPI) refuseReported(r *code.Ruleset) error {
	for _, check := range findRule(r.Rules, "required_status_checks").GetRequiredStatusChecks().GetRequiredStatusChecks() {
		if s.noReported && check.Source == code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Required check %q has an unsupported source", check.Context))
		}
	}
	return nil
}

func newRulesetAPI(t *testing.T) *rulesetAPI {
	t.Helper()
	mux := readServer(t)
	s := &rulesetAPI{}
	find := func(repo, id string) (int, error) {
		for i, r := range s.rulesets {
			if repo == "repo1" && r.Id == id {
				return i, nil
			}
		}
		return 0, connect.NewError(connect.CodeNotFound, fmt.Errorf("Ruleset not found"))
	}
	handle(t, mux, s, codev1beta2connect.RulesetServiceListRepositoryRulesetsProcedure, func(req *code.ListRepositoryRulesetsRequest) (*code.ListRepositoryRulesetsResponse, error) {
		return &code.ListRepositoryRulesetsResponse{Rulesets: s.rulesets}, nil
	})
	handle(t, mux, s, codev1beta2connect.RulesetServiceGetRepositoryRulesetProcedure, func(req *code.GetRepositoryRulesetRequest) (*code.GetRepositoryRulesetResponse, error) {
		i, err := find(req.RepositoryId, req.RulesetId)
		if err != nil {
			return nil, err
		}
		return &code.GetRepositoryRulesetResponse{Ruleset: s.rulesets[i]}, nil
	})
	handle(t, mux, s, codev1beta2connect.RulesetServiceCreateRepositoryRulesetProcedure, func(req *code.CreateRepositoryRulesetRequest) (*code.CreateRepositoryRulesetResponse, error) {
		if err := s.refuseReported(req.Ruleset); err != nil {
			return nil, err
		}
		s.writes++
		stored := proto.Clone(req.Ruleset).(*code.Ruleset)
		stored.Id, stored.RepositoryId = fmt.Sprintf("rs_%d", len(s.rulesets)+1), req.RepositoryId
		s.storeOptions(stored, nil)
		s.rulesets = append(s.rulesets, stored)
		return &code.CreateRepositoryRulesetResponse{Ruleset: stored, Warnings: s.warnings}, nil
	})
	handle(t, mux, s, codev1beta2connect.RulesetServiceUpdateRepositoryRulesetProcedure, func(req *code.UpdateRepositoryRulesetRequest) (*code.UpdateRepositoryRulesetResponse, error) {
		i, err := find(req.RepositoryId, req.RulesetId)
		if err != nil {
			return nil, err
		}
		if err := s.refuseReported(req.Ruleset); err != nil {
			return nil, err
		}
		s.writes++
		stored := proto.Clone(req.Ruleset).(*code.Ruleset)
		stored.Id, stored.RepositoryId = req.RulesetId, req.RepositoryId
		s.storeOptions(stored, s.rulesets[i])
		s.rulesets[i] = stored
		return &code.UpdateRepositoryRulesetResponse{Ruleset: stored, Warnings: s.warnings}, nil
	})
	handle(t, mux, s, codev1beta2connect.RulesetServiceDeleteRepositoryRulesetProcedure, func(req *code.DeleteRepositoryRulesetRequest) (*code.DeleteRepositoryRulesetResponse, error) {
		i, err := find(req.RepositoryId, req.RulesetId)
		if err != nil {
			return nil, err
		}
		s.writes++
		s.rulesets = append(s.rulesets[:i], s.rulesets[i+1:]...)
		return &code.DeleteRepositoryRulesetResponse{}, nil
	})
	handle(t, mux, s, codev1beta2connect.RulesetServiceListRulesetMatchingBranchesProcedure, func(req *code.ListRulesetMatchingBranchesRequest) (*code.ListRulesetMatchingBranchesResponse, error) {
		if s.older {
			return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("unimplemented"))
		}
		s.tried = req.Conditions.GetRefName()
		return &code.ListRulesetMatchingBranchesResponse{Branches: []string{"refs/heads/release/1", "refs/heads/release/2"}, Total: s.total}, nil
	})
	return s
}

func ruleset(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return execute(t, append(append([]string{"ruleset"}, args...), "--repo", "repo1", "--org", "test-org", "--token", "test-token")...)
}

func TestRulesetCreateEditDisableAndDelete(t *testing.T) {
	s := newRulesetAPI(t)
	out, err := ruleset(t, "create", "--name", "Protect main", "--require-check", "CI", "--require-job", "CI / Test", "--require-agent-check", "Security",
		"--required-approvals", "1", "--dismiss-stale-reviews", "--allow-merge-method", "squash", "--block-force-push", "--block-deletion")
	want := "Created ruleset rs_1\nProtect main (rs_1)\nEnforcement: disabled\nBranches: ~DEFAULT_BRANCH\nBypass: organization owners, on the record\nRules:\n" +
		"  required_status_checks: CI (workflow), CI / Test (job), Security (agent check)\n  merge_request: 1 approval, dismiss stale reviews on push, allows squash\n  non_fast_forward\n  deletion\n"
	if err != nil || out != want {
		t.Fatalf("create:\n%s\n%v\nwant:\n%s", out, err, want)
	}
	stored := s.rulesets[0]
	if stored.Target != code.Ruleset_TARGET_BRANCH || stored.Enforcement != code.Ruleset_ENFORCEMENT_DISABLED || len(stored.BypassActors) != 1 {
		t.Fatalf("stored %v", stored)
	}

	// An edit keeps everything it does not name: one flag of a rule changes that setting only.
	out, err = ruleset(t, "edit", "rs_1", "--enforcement", "active", "--required-approvals", "2", "--require-check", "Build", "--remove-rule", "deletion", "--exclude", "refs/heads/wip")
	if err != nil || !strings.Contains(out, "Enforcement: active\nBranches: ~DEFAULT_BRANCH (except refs/heads/wip)\n") ||
		!strings.Contains(out, "required_status_checks: CI / Test (job), Security (agent check), Build (workflow)\n  merge_request: 2 approvals, dismiss stale reviews on push, allows squash\n  non_fast_forward\n") ||
		strings.Contains(out, "deletion") {
		t.Fatalf("edit: %q %v", out, err)
	}
	if out, err = ruleset(t, "edit", "rs_1", "--enforcement", "disabled", "--owner-bypass=false"); err != nil || !strings.Contains(out, "Enforcement: disabled") || !strings.Contains(out, "Bypass: nobody") || len(s.rulesets[0].Rules) != 3 {
		t.Fatalf("disable: %q %v", out, err)
	}
	if out, err = ruleset(t, "list"); err != nil || out != "rs_1\tdisabled\t3 rules\tProtect main\n" {
		t.Fatalf("list: %q %v", out, err)
	}

	// view --output json round-trips through --file.
	out, err = ruleset(t, "view", "rs_1", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "ruleset.json")
	if err := os.WriteFile(file, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	// A copy of an enforced ruleset is stored disabled, like every new ruleset.
	if _, err = ruleset(t, "edit", "rs_1", "--enforcement", "active"); err != nil {
		t.Fatal(err)
	}
	if out, err = ruleset(t, "view", "rs_1", "--output", "json"); err != nil || !strings.Contains(out, "ENFORCEMENT_ACTIVE") {
		t.Fatalf("%q %v", out, err)
	}
	active := filepath.Join(t.TempDir(), "active.json")
	if err := os.WriteFile(active, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err = ruleset(t, "create", "--file", active, "--name", "Copy"); err != nil || !strings.Contains(out, "Copy (rs_2)\nEnforcement: disabled\n") || len(s.rulesets[1].Rules) != 3 {
		t.Fatalf("create from file: %q %v", out, err)
	}
	bare := filepath.Join(t.TempDir(), "bare.json")
	if err := os.WriteFile(bare, []byte(`{"name":"Bare","rules":[{"deletion":{}},{"requiredStatusChecks":{"requiredStatusChecks":[{"context":"Old"}]}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err = ruleset(t, "create", "--file", bare, "--enforcement", "active"); err != nil || !strings.Contains(out, "Bare (rs_3)\nEnforcement: active\nBranches: ~DEFAULT_BRANCH\nBypass: nobody\n") || s.rulesets[2].Target != code.Ruleset_TARGET_BRANCH {
		t.Fatalf("create from a bare file: %q %v", out, err)
	}
	// A check stored without a source is a workflow, and --require-check replaces it.
	if out, err = ruleset(t, "edit", "rs_3", "--require-check", "New"); err != nil || !strings.Contains(out, "required_status_checks: New (workflow)\n") || strings.Contains(out, "Old") {
		t.Fatalf("replace a check without a source: %q %v", out, err)
	}
	if _, err = ruleset(t, "delete", "rs_3"); err != nil {
		t.Fatal(err)
	}
	if out, err = ruleset(t, "edit", "rs_2", "--file", file); err != nil || !strings.Contains(out, "Protect main (rs_2)") {
		t.Fatalf("edit from file: %q %v", out, err)
	}
	stdin, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	terminal := os.Stdin
	os.Stdin = stdin
	out, err = ruleset(t, "edit", "rs_2", "--file", "-", "--name", "Piped")
	os.Stdin = terminal
	if err != nil || !strings.Contains(out, "Piped (rs_2)") || len(s.rulesets[1].Rules) != 3 {
		t.Fatalf("edit from standard input: %q %v", out, err)
	}
	if out, err = ruleset(t, "delete", "rs_2"); err != nil || out != "Deleted ruleset rs_2\n" || len(s.rulesets) != 1 {
		t.Fatalf("delete: %q %v", out, err)
	}
	if out, err = ruleset(t, "delete", "rs_2", "--output", "json"); connect.CodeOf(err) != connect.CodeNotFound || out != "" {
		t.Fatalf("second delete: %q %v", out, err)
	}
}

func TestRulesetInvalidInputMakesNoWrite(t *testing.T) {
	s := newRulesetAPI(t)
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "One", Rules: []*code.RulesetRule{presenceRules[1].make()}}}
	// A rule of a type this build does not know reads back as {}.
	unknown := filepath.Join(t.TempDir(), "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"name":"Newer","rules":[{"deletion":{}},{}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"create", "--block-deletion"},
		{"create", "--name", "No rules"},
		{"create", "--name", "X", "--block-deletion", "--enforcement", "evaluate"},
		{"create", "--name", "X", "--require-check", " "},
		{"create", "--name", "X", "--required-approvals", "1", "--allow-merge-method", "fast-forward"},
		{"create", "--name", "X", "--block-deletion", "--include", ""},
		{"create", "--file", filepath.Join(t.TempDir(), "missing.json")},
		{"create", "--file", unknown},
		{"edit", "rs_1", "--file", unknown},
		{"edit", "rs_1"},
		{"edit", "rs_1", "--remove-rule", "force_push"},
		{"edit", "rs_1", "--remove-rule", "deletion"},
		{"edit", " ", "--name", "X"},
		{"view", "rs_1", "--output", "yaml"},
		{"delete"},
	} {
		if out, err := ruleset(t, args...); err == nil || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if s.writes != 0 {
		t.Fatalf("invalid input wrote %d times", s.writes)
	}
}

// A refusal is printed as the API gave it; an API without rulesets is named, whether it says Unimplemented or 404.
func TestRulesetRefusalsAndAnAPIWithoutRulesets(t *testing.T) {
	s := newRulesetAPI(t)
	commands := [][]string{{"list"}, {"view", "rs_1"}, {"create", "--name", "X", "--block-deletion"}, {"edit", "rs_1", "--name", "Y"}, {"delete", "rs_1"}}
	for _, refusal := range []connect.Code{connect.CodePermissionDenied, connect.CodeUnimplemented} {
		s.refusal = refusal
		for _, args := range commands {
			out, err := ruleset(t, args...)
			named := err != nil && strings.Contains(err.Error(), "rulesets are not enabled for this organization")
			if connect.CodeOf(err) != refusal || out != "" || named != (refusal == connect.CodeUnimplemented) {
				t.Errorf("%s %v: %q %v", refusal, args, out, err)
			}
		}
	}
	readServer(t).HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"message":"Route POST:%s not found","error":"Not Found","statusCode":404}`, r.URL.Path)
	})
	for _, args := range commands {
		if out, err := ruleset(t, args...); err == nil || out != "" || !strings.Contains(err.Error(), "rulesets are not enabled for this organization") {
			t.Errorf("old API %v: %q %v", args, out, err)
		}
	}
}

func TestRulesetJSONIsTheAPIResponse(t *testing.T) {
	s := newRulesetAPI(t)
	out, err := ruleset(t, "create", "--name", "A\x1b[31m", "--require-merge-queue", "--enforcement", "active", "--output", "json")
	var created code.CreateRepositoryRulesetResponse
	if err != nil || protojson.Unmarshal([]byte(out), &created) != nil || created.Ruleset.Id != "rs_1" || created.Ruleset.Enforcement != code.Ruleset_ENFORCEMENT_ACTIVE {
		t.Fatalf("%q %v", out, err)
	}
	if out, err = ruleset(t, "list"); err != nil || strings.ContainsRune(out, '\x1b') {
		t.Fatalf("list printed a control character: %q %v", out, err)
	}
	var listed code.ListRepositoryRulesetsResponse
	if out, err = ruleset(t, "list", "--output", "json"); err != nil || protojson.Unmarshal([]byte(out), &listed) != nil || len(listed.Rulesets) != len(s.rulesets) {
		t.Fatalf("%q %v", out, err)
	}
}

func TestRulesetSavePrintsTheWarningsOfTheAPI(t *testing.T) {
	s := newRulesetAPI(t)
	s.warnings = []*code.RulesetWarning{{Reason: "check_never_ran", Message: "Check \"CI\x1b\" has not run here in 28 days", Context: "CI"}, {Reason: "check_never_ran", Context: "Build"}}
	run := func(args ...string) (string, string) {
		cmd := NewCmdCode()
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		var out, notes bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&notes)
		cmd.SetArgs(append(append([]string{"ruleset"}, args...), "--repo", "repo1", "--org", "test-org", "--token", "test-token"))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String(), notes.String()
	}
	warned := "Warning: Check \"CI \" has not run here in 28 days\nWarning: check never ran Build\n"
	if out, notes := run("create", "--name", "X", "--require-check", "CI", "--enforcement", "active"); !strings.HasPrefix(out, "Created ruleset rs_1\n") || notes != warned {
		t.Fatalf("%q %q", out, notes)
	}
	if _, notes := run("edit", "rs_1", "--enforcement", "disabled"); notes != "This ruleset is disabled and refuses nothing. Enforce it with `depot code ruleset edit rs_1 --enforcement active`.\n"+warned {
		t.Fatalf("%q", notes)
	}
	s.warnings = nil
	if _, notes := run("edit", "rs_1", "--enforcement", "active"); notes != "" {
		t.Fatalf("a save without warnings printed %q", notes)
	}
}

// Patterns reach the API as typed: the API owns the matching, so the CLI neither expands nor rewrites them.
func TestRulesetBranchPatternsAreSentAsTyped(t *testing.T) {
	s := newRulesetAPI(t)
	include, exclude := []string{"refs/heads/release/*", "refs/heads/hotfix/**/*"}, []string{"refs/heads/release/next/[0-9]?"}
	out, err := ruleset(t, "create", "--name", "Releases", "--include", include[0], "--include", include[1], "--exclude", exclude[0], "--block-push")
	if err != nil || !strings.Contains(out, "Branches: refs/heads/release/*, refs/heads/hotfix/**/* (except refs/heads/release/next/[0-9]?)\n") {
		t.Fatalf("create: %q %v", out, err)
	}
	refs := s.rulesets[0].Conditions.RefName
	if !slices.Equal(refs.Include, include) || !slices.Equal(refs.Exclude, exclude) || ruleType(s.rulesets[0].Rules[0]) != "update" {
		t.Fatalf("stored %v", s.rulesets[0])
	}
	if out, err = ruleset(t, "edit", "rs_1", "--include", "refs/heads/**/*"); err != nil || !slices.Equal(s.rulesets[0].Conditions.RefName.Include, []string{"refs/heads/**/*"}) {
		t.Fatalf("edit: %q %v", out, err)
	}
	for _, command := range []string{"create", "edit"} {
		help, err := execute(t, "ruleset", command, "--help")
		if err != nil || !strings.Contains(help, "**/ stands for any number of") || strings.Contains(help, `/**"`) || !strings.Contains(help, "existing branch, by push or merge") {
			t.Fatalf("%s --help: %v\n%s", command, err, help)
		}
	}
}

// `branches` asks the API which branches conditions select: typed ones, a saved ruleset's, or a saved ruleset's with one list replaced.
func TestRulesetBranchesAsksTheAPIAndSavesNothing(t *testing.T) {
	s := newRulesetAPI(t)
	s.total = 2
	if _, err := ruleset(t, "create", "--name", "Releases", "--include", "refs/heads/release/*", "--exclude", "refs/heads/release/next", "--block-push"); err != nil {
		t.Fatal(err)
	}
	writes := s.writes
	// The count goes to standard error, so this reads both streams.
	ruleset := func(args ...string) (string, error) {
		cmd := NewCmdCode()
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append(append([]string{"ruleset"}, args...), "--repo", "repo1", "--org", "test-org", "--token", "test-token"))
		err := cmd.Execute()
		return out.String(), err
	}
	for _, c := range []struct {
		args             []string
		include, exclude []string
	}{
		{[]string{"--include", "refs/heads/qa/**/*"}, []string{"refs/heads/qa/**/*"}, nil},
		{[]string{"rs_1"}, []string{"refs/heads/release/*"}, []string{"refs/heads/release/next"}},
		{[]string{"rs_1", "--exclude", "refs/heads/release/[0-9]"}, []string{"refs/heads/release/*"}, []string{"refs/heads/release/[0-9]"}},
	} {
		out, err := ruleset(append([]string{"branches"}, c.args...)...)
		if err != nil || !strings.Contains(out, "refs/heads/release/1\nrefs/heads/release/2\n") || !strings.Contains(out, "2 branches selected\n") {
			t.Fatalf("%v: %q %v", c.args, out, err)
		}
		if !slices.Equal(s.tried.Include, c.include) || !slices.Equal(s.tried.Exclude, c.exclude) {
			t.Fatalf("%v sent %v", c.args, s.tried)
		}
	}
	s.total = 240
	if out, err := ruleset("branches", "rs_1"); err != nil || !strings.Contains(out, "240 branches selected, the first 2 shown\n") {
		t.Fatalf("truncated: %q %v", out, err)
	}
	if out, err := ruleset("branches", "rs_1", "--output", "json"); err != nil || !strings.Contains(strings.ReplaceAll(out, " ", ""), `"total":240`) || strings.Contains(out, "selected") {
		t.Fatalf("json: %q %v", out, err)
	}
	stored := s.rulesets[0].Conditions.RefName
	if s.writes != writes || !slices.Equal(stored.Exclude, []string{"refs/heads/release/next"}) {
		t.Fatalf("branches wrote: %d writes, stored %v", s.writes-writes, stored)
	}
	s.tried = nil
	for _, args := range [][]string{{"branches"}, {"branches", "--include", " "}, {"branches", "rs_9"}} {
		if out, err := ruleset(args...); err == nil || s.tried != nil {
			t.Fatalf("%v: %q, asked %v", args, out, s.tried)
		}
	}
	s.older = true
	if _, err := ruleset("branches", "--include", "refs/heads/*"); err == nil || !strings.Contains(err.Error(), "cannot list the branches") {
		t.Fatalf("older API: %v", err)
	}
}

// A reported check is its own source: it sits beside a workflow of the same name, and an edit of one source leaves the other.
func TestRulesetRequiresAReportedCheck(t *testing.T) {
	s := newRulesetAPI(t)
	out, err := ruleset(t, "create", "--name", "Main", "--require-check", "lint", "--require-reported-check", "lint", "--require-reported-check", "vendor/scan")
	if err != nil || !strings.Contains(out, "required_status_checks: lint (workflow), lint (reported check), vendor/scan (reported check)\n") {
		t.Fatalf("create: %q %v", out, err)
	}
	checks := s.rulesets[0].Rules[0].GetRequiredStatusChecks().RequiredStatusChecks
	if len(checks) != 3 || checks[1].Context != "lint" || checks[1].Source != code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED {
		t.Fatalf("stored %v", checks)
	}
	if out, err = ruleset(t, "edit", "rs_1", "--require-reported-check", "deploy-preview"); err != nil || !strings.Contains(out, "required_status_checks: lint (workflow), deploy-preview (reported check)\n") {
		t.Fatalf("edit: %q %v", out, err)
	}
	if _, err = ruleset(t, "edit", "rs_1", "--require-reported-check", " "); err == nil {
		t.Fatal("a blank name was taken")
	}
	for _, command := range []string{"create", "edit"} {
		if help, err := execute(t, "ruleset", command, "--help"); err != nil || !strings.Contains(help, "--require-reported-check stringArray") {
			t.Fatalf("%s --help does not list the flag: %v\n%s", command, err, help)
		}
	}
	// Where reported checks are off the API refuses the source; the CLI says why and nothing is saved.
	s.noReported = true
	writes := s.writes
	for _, args := range [][]string{{"create", "--name", "Other", "--require-reported-check", "scan"}, {"edit", "rs_1", "--name", "Renamed"}} {
		out, err := ruleset(t, args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "reported checks are not enabled for this organization") || !strings.Contains(err.Error(), "has an unsupported source") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	// A refusal that names another check is not put down to reported checks being off.
	s.noReported, s.refusal = false, connect.CodeInvalidArgument
	if _, err := ruleset(t, "edit", "rs_1", "--name", "Renamed"); err == nil || strings.Contains(err.Error(), "reported checks are not enabled") {
		t.Fatalf("other refusal: %v", err)
	}
	if s.writes != writes {
		t.Fatal("a refused save was stored")
	}
}

// The review rule is named merge_request. GitHub's name, pull_request, is read wherever a type is typed or a file
// names it, and is never sent: an API from before DEP-9590 drops the field that carries it.
func TestRulesetReviewRuleUnderEitherName(t *testing.T) {
	s := newRulesetAPI(t)
	review := func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_MergeRequest{MergeRequest: &code.MergeRequestRule{RequiredApprovingReviewCount: 2, DismissStaleReviewsOnPush: true}}}
	}
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "Protect main"}}
	for _, typed := range []string{"pull_request", "merge_request"} {
		s.rulesets[0].Rules = []*code.RulesetRule{review(), {Rule: &code.RulesetRule_Deletion{}}}
		out, err := ruleset(t, "view", "rs_1")
		if err != nil || !strings.Contains(out, "  merge_request: 2 approvals, dismiss stale reviews on push\n") || strings.Contains(out, "pull_request") {
			t.Fatalf("view: %q %v", out, err)
		}
		if out, err = ruleset(t, "view", "rs_1", "--output", "json"); err != nil || !strings.Contains(out, `"mergeRequest"`) || strings.Contains(out, `"pullRequest"`) {
			t.Fatalf("view as JSON: %q %v", out, err)
		}
		if out, err = ruleset(t, "edit", "rs_1", "--remove-rule", typed); err != nil || strings.Contains(out, "merge_request") || len(s.rulesets[0].Rules) != 1 {
			t.Fatalf("--remove-rule %s: %q %v", typed, out, err)
		}
	}
	for i, field := range []string{"pullRequest", "mergeRequest", "pull_request", "merge_request"} {
		file := filepath.Join(t.TempDir(), "ruleset.json")
		if err := os.WriteFile(file, []byte(`{"name":"From a file","rules":[{"`+field+`":{"requiredApprovingReviewCount":2,"dismissStaleReviewsOnPush":true}}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := ruleset(t, "create", "--file", file)
		stored := s.rulesets[i+1].Rules
		if err != nil || !strings.Contains(out, "  merge_request: 2 approvals, dismiss stale reviews on push\n") || len(stored) != 1 || stored[0].GetMergeRequest().GetRequiredApprovingReviewCount() != 2 {
			t.Fatalf("file naming %s: %q %v %v", field, out, err, stored)
		}
		// A flag of the rule changes that setting of the rule the file named, and leaves one rule.
		out, err = ruleset(t, "create", "--file", file, "--required-approvals", "3")
		stored = s.rulesets[len(s.rulesets)-1].Rules
		if err != nil || len(stored) != 1 || stored[0].GetMergeRequest().GetRequiredApprovingReviewCount() != 3 || !stored[0].GetMergeRequest().GetDismissStaleReviewsOnPush() {
			t.Fatalf("file naming %s with a flag: %q %v %v", field, out, err, stored)
		}
		s.rulesets = s.rulesets[:len(s.rulesets)-1]
	}
	both := filepath.Join(t.TempDir(), "both.json")
	if err := os.WriteFile(both, []byte(`{"name":"Both","rules":[{"pullRequest":{}},{"mergeRequest":{}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writes := s.writes
	if out, err := ruleset(t, "create", "--file", both); err == nil || !strings.Contains(err.Error(), "keep one") || s.writes != writes {
		t.Fatalf("a file naming the review rule both ways was saved: %q %v", out, err)
	}
}

// optionsSent lists the approval options a review rule carries, as "name=value", in field order.
func optionsSent(rule *code.MergeRequestRule) string {
	sent := make([]string, 0, 4)
	if rule != nil && rule.AuthorCanApprove != nil {
		sent = append(sent, fmt.Sprintf("author=%t", rule.GetAuthorCanApprove()))
	}
	if rule != nil && rule.RequiredApprovalsFromPeople != nil {
		sent = append(sent, fmt.Sprintf("people=%d", rule.GetRequiredApprovalsFromPeople()))
	}
	if rule != nil && rule.AgentsCanApprove != nil {
		sent = append(sent, fmt.Sprintf("agents=%t", rule.GetAgentsCanApprove()))
	}
	if rule != nil && rule.AppsCanApprove != nil {
		sent = append(sent, fmt.Sprintf("apps=%t", rule.GetAppsCanApprove()))
	}
	return strings.Join(sent, " ")
}

// The four approval options are sent only when named: the API stores false and 0 for a new rule and keeps what an
// update leaves out, so a flag that was not passed must not reach it.
func TestRulesetApprovalOptionsAreSentOnlyWhenNamed(t *testing.T) {
	s := newRulesetAPI(t)
	s.options = true
	for _, c := range []struct {
		args []string
		sent string
	}{
		{nil, ""},
		{[]string{"--author-can-approve"}, "author=true"},
		{[]string{"--author-can-approve=false"}, "author=false"},
		{[]string{"--required-approvals-from-people", "1"}, "people=1"},
		{[]string{"--agents-can-approve"}, "agents=true"},
		{[]string{"--agents-can-approve=false"}, "agents=false"},
		{[]string{"--apps-can-approve"}, "apps=true"},
		{[]string{"--apps-can-approve=false"}, "apps=false"},
		{[]string{"--author-can-approve", "--required-approvals-from-people", "2", "--agents-can-approve", "--apps-can-approve"}, "author=true people=2 agents=true apps=true"},
	} {
		if out, err := ruleset(t, append([]string{"create", "--name", "Reviewed", "--required-approvals", "2"}, c.args...)...); err != nil || optionsSent(s.sent) != c.sent {
			t.Fatalf("create %v sent %q, want %q: %q %v", c.args, optionsSent(s.sent), c.sent, out, err)
		}
	}
	// One of the four alone makes a review rule, as every flag of that rule does.
	if out, err := ruleset(t, "create", "--name", "Agents", "--agents-can-approve"); err != nil || !strings.Contains(out, "  merge_request: 0 approvals, 0 from people, author can approve: no, agents can approve: yes, apps can approve: no\n") {
		t.Fatalf("create with one option: %q %v", out, err)
	}

	// rs_9 has all four on. view prints them, in text and as the API names them in JSON.
	text := "  merge_request: 2 approvals, 2 from people, author can approve: yes, agents can approve: yes, apps can approve: yes\n"
	out, err := ruleset(t, "view", "rs_9")
	if err != nil || !strings.Contains(out, text) {
		t.Fatalf("view: %q %v", out, err)
	}
	viewed, err := ruleset(t, "view", "rs_9", "--output", "json")
	for _, field := range []string{`"authorCanApprove": true`, `"requiredApprovalsFromPeople": 2`, `"agentsCanApprove": true`, `"appsCanApprove": true`} {
		if err != nil || !strings.Contains(strings.Join(strings.Fields(viewed), " "), field) {
			t.Fatalf("view as JSON lacks %s: %q %v", field, viewed, err)
		}
	}

	// An edit that names none of the four sends none, whatever else of the rule it changes.
	for _, args := range [][]string{{"--name", "Renamed"}, {"--required-approvals", "3"}, {"--dismiss-stale-reviews"}} {
		if out, err = ruleset(t, append([]string{"edit", "rs_9"}, args...)...); err != nil || optionsSent(s.sent) != "" || !strings.Contains(out, "2 from people, author can approve: yes, agents can approve: yes, apps can approve: yes") {
			t.Fatalf("edit %v sent %q: %q %v", args, optionsSent(s.sent), out, err)
		}
	}
	// An edit that names one sends that one, and the others stay as stored.
	for _, c := range []struct {
		args       []string
		sent, text string
	}{
		{[]string{"--agents-can-approve=false"}, "agents=false", "3 approvals, 2 from people, author can approve: yes, agents can approve: no, apps can approve: yes"},
		{[]string{"--required-approvals-from-people", "0"}, "people=0", "3 approvals, 0 from people, author can approve: yes, agents can approve: no, apps can approve: yes"},
		{[]string{"--author-can-approve=false", "--name", "Strict"}, "author=false", "3 approvals, 0 from people, author can approve: no, agents can approve: no, apps can approve: yes"},
		{[]string{"--apps-can-approve=false"}, "apps=false", "3 approvals, 0 from people, author can approve: no, agents can approve: no, apps can approve: no"},
	} {
		if out, err = ruleset(t, append([]string{"edit", "rs_9"}, c.args...)...); err != nil || optionsSent(s.sent) != c.sent || !strings.Contains(out, c.text) {
			t.Fatalf("edit %v sent %q, want %q: %q %v", c.args, optionsSent(s.sent), c.sent, out, err)
		}
	}

	// A file sends the options it holds: all four from view's JSON, and none or one from a file that leaves them out.
	write := func(body string) string {
		file := filepath.Join(t.TempDir(), "ruleset.json")
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	if out, err = ruleset(t, "edit", "rs_9", "--file", write(viewed)); err != nil || optionsSent(s.sent) != "author=true people=2 agents=true apps=true" || !strings.Contains(out, text) {
		t.Fatalf("edit from view's JSON sent %q: %q %v", optionsSent(s.sent), out, err)
	}
	for _, c := range []struct{ options, flag, sent, text string }{
		{"", "", "", "2 approvals, 2 from people, author can approve: yes, agents can approve: yes, apps can approve: yes"},
		{`,"agentsCanApprove":false`, "", "agents=false", "2 approvals, 2 from people, author can approve: yes, agents can approve: no, apps can approve: yes"},
		{`,"required_approvals_from_people":1`, "--apps-can-approve=false", "people=1 apps=false", "2 approvals, 1 from people, author can approve: yes, agents can approve: no, apps can approve: no"},
	} {
		args := []string{"edit", "rs_9", "--file", write(`{"name":"From a file","rules":[{"mergeRequest":{"requiredApprovingReviewCount":2` + c.options + `}}]}`)}
		if c.flag != "" {
			args = append(args, c.flag)
		}
		if out, err = ruleset(t, args...); err != nil || optionsSent(s.sent) != c.sent || !strings.Contains(out, c.text) {
			t.Fatalf("edit from a file with %q sent %q, want %q: %q %v", c.options, optionsSent(s.sent), c.sent, out, err)
		}
	}
	if out, err = ruleset(t, "create", "--file", write(viewed), "--name", "Copy"); err != nil || optionsSent(s.sent) != "author=true people=2 agents=true apps=true" {
		t.Fatalf("create from view's JSON sent %q: %q %v", optionsSent(s.sent), out, err)
	}

	for _, command := range []string{"create", "edit"} {
		help, err := execute(t, "ruleset", command, "--help")
		for _, flag := range []string{"--author-can-approve", "--required-approvals-from-people uint32", "--agents-can-approve", "--apps-can-approve"} {
			if err != nil || !strings.Contains(help, flag) {
				t.Fatalf("%s --help does not list %s: %v\n%s", command, flag, err, help)
			}
		}
	}
}

// Requiring the merge queue where it is already required keeps the queue's stored settings.
func TestRulesetRequireMergeQueueKeepsItsSettings(t *testing.T) {
	s := newRulesetAPI(t)
	queue := &code.MergeQueueRule{MergeMethod: code.MergeQueueRule_MERGE_METHOD_SQUASH, MaxEntriesToMerge: proto.Uint32(5)}
	s.rulesets = []*code.Ruleset{{Id: "rs_1", RepositoryId: "repo1", Name: "Queued", Rules: []*code.RulesetRule{{Rule: &code.RulesetRule_MergeQueue{MergeQueue: queue}}}}}
	if out, err := ruleset(t, "edit", "rs_1", "--require-merge-queue", "--block-deletion"); err != nil || !proto.Equal(s.rulesets[0].Rules[0].GetMergeQueue(), queue) || len(s.rulesets[0].Rules) != 2 {
		t.Fatalf("edit: %q %v, stored %v", out, err, s.rulesets[0].Rules)
	}
	if out, err := ruleset(t, "edit", "rs_1", "--require-merge-queue=false"); err != nil || len(s.rulesets[0].Rules) != 1 || ruleType(s.rulesets[0].Rules[0]) != "deletion" {
		t.Fatalf("remove: %q %v", out, err)
	}
}

// The push confirmation is sent only when named: the API turns it on for a new ruleset and keeps what an update
// leaves out, and stores it only while organization owners can bypass.
func TestRulesetPushConfirmationIsSentOnlyWhenNamed(t *testing.T) {
	s := newRulesetAPI(t)
	s.options = true
	const on, off = "Bypass: organization owners, on the record; a push needs `git push -o confirm_bypass`\n", "Bypass: organization owners, on the record; a push goes through without asking\n"
	for _, c := range []struct {
		args       []string
		sent, text string
	}{
		{nil, "unsent", on},
		{[]string{"--confirm-push-bypass"}, "true", on},
		{[]string{"--confirm-push-bypass=false"}, "false", off},
		{[]string{"--confirm-push-bypass=false", "--owner-bypass"}, "false", off},
		{[]string{"--owner-bypass=false"}, "unsent", "Bypass: nobody\n"},
	} {
		if out, err := ruleset(t, append([]string{"create", "--name", "Pushes", "--block-push"}, c.args...)...); err != nil || s.confirm != c.sent || !strings.Contains(out, c.text) {
			t.Fatalf("create %v sent %q, want %q: %q %v", c.args, s.confirm, c.sent, out, err)
		}
	}

	// rs_3 has it off. view prints that, in text and as the API names it in JSON.
	out, err := ruleset(t, "view", "rs_3")
	if err != nil || !strings.Contains(out, off) {
		t.Fatalf("view: %q %v", out, err)
	}
	viewed, err := ruleset(t, "view", "rs_3", "--output", "json")
	if err != nil || !strings.Contains(viewed, `"requirePushBypassConfirmation":`) || !strings.Contains(strings.Join(strings.Fields(viewed), " "), `"requirePushBypassConfirmation": false`) {
		t.Fatalf("view as JSON: %q %v", viewed, err)
	}

	// An edit that does not name it sends nothing and the stored value stays; one that names it sends that value.
	for _, c := range []struct {
		args       []string
		sent, text string
	}{
		{[]string{"--name", "Renamed"}, "unsent", off},
		{[]string{"--owner-bypass"}, "unsent", off},
		{[]string{"--confirm-push-bypass"}, "true", on},
		{[]string{"--block-deletion"}, "unsent", on},
		{[]string{"--confirm-push-bypass=false", "--name", "Quiet"}, "false", off},
	} {
		if out, err = ruleset(t, append([]string{"edit", "rs_3"}, c.args...)...); err != nil || s.confirm != c.sent || !strings.Contains(out, c.text) {
			t.Fatalf("edit %v sent %q, want %q: %q %v", c.args, s.confirm, c.sent, out, err)
		}
	}

	// A file sends the value it holds, a file without one sends none, and the flag applies on top of either.
	write := func(body string) string {
		file := filepath.Join(t.TempDir(), "ruleset.json")
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	before := proto.Clone(s.rulesets[2]).(*code.Ruleset)
	if viewed, err = ruleset(t, "view", "rs_3", "--output", "json"); err != nil {
		t.Fatal(err)
	}
	if out, err = ruleset(t, "edit", "rs_3", "--file", write(viewed)); err != nil || s.confirm != "false" || !strings.Contains(out, off) || !proto.Equal(s.rulesets[2], before) {
		t.Fatalf("edit from view's JSON sent %q: %q %v, stored %v, want %v", s.confirm, out, err, s.rulesets[2], before)
	}
	const bare = `{"name":"From a file","bypassActors":[{"actorType":"ACTOR_TYPE_ORGANIZATION_ADMIN","bypassMode":"BYPASS_MODE_ALWAYS"}],"rules":[{"update":{}}]}`
	for _, c := range []struct {
		command    []string
		flag       string
		sent, text string
	}{
		{[]string{"edit", "rs_3"}, "", "unsent", off},
		{[]string{"edit", "rs_3"}, "--confirm-push-bypass", "true", on},
		{[]string{"create"}, "", "unsent", on},
		{[]string{"create"}, "--confirm-push-bypass=false", "false", off},
	} {
		args := append(c.command, "--file", write(bare))
		if c.flag != "" {
			args = append(args, c.flag)
		}
		if out, err = ruleset(t, args...); err != nil || s.confirm != c.sent || !strings.Contains(out, c.text) {
			t.Fatalf("%v from a file with %q sent %q, want %q: %q %v", c.command, c.flag, s.confirm, c.sent, out, err)
		}
	}
	if out, err = ruleset(t, "create", "--file", write(viewed), "--name", "Copy"); err != nil || s.confirm != "false" || !strings.Contains(out, off) {
		t.Fatalf("create from view's JSON sent %q: %q %v", s.confirm, out, err)
	}

	// The setting is the owners' bypass's: naming it where nobody can bypass is refused, and nothing is saved.
	writes := s.writes
	const nobody = `{"name":"Nobody","rules":[{"update":{}}]}`
	for _, args := range [][]string{
		{"create", "--name", "Closed", "--block-push", "--owner-bypass=false", "--confirm-push-bypass=false"},
		{"create", "--name", "Closed", "--block-push", "--owner-bypass=false", "--confirm-push-bypass"},
		{"edit", "rs_3", "--owner-bypass=false", "--confirm-push-bypass=false"},
		{"edit", "rs_3", "--owner-bypass=false", "--confirm-push-bypass"},
		{"edit", "rs_5", "--confirm-push-bypass=false"},
		{"edit", "rs_3", "--file", write(nobody), "--confirm-push-bypass=false"},
		{"create", "--file", write(nobody), "--confirm-push-bypass"},
	} {
		if out, err = ruleset(t, args...); err == nil || !strings.Contains(err.Error(), "--confirm-push-bypass only applies while organization owners can bypass the ruleset") || s.writes != writes {
			t.Fatalf("%v: %q %v, %d writes", args, out, err, s.writes-writes)
		}
	}

	// An API from before the setting sends none, and view says nothing about it.
	s.options = false
	if out, err = ruleset(t, "create", "--name", "Older", "--block-push"); err != nil || !strings.Contains(out, "Bypass: organization owners, on the record\nRules:") {
		t.Fatalf("an API without the setting: %q %v", out, err)
	}
	// The save happened, so the ruleset is printed, and the error says the setting alone was not stored.
	for _, args := range [][]string{{"edit", "rs_3", "--confirm-push-bypass"}, {"create", "--name", "Older too", "--block-push", "--confirm-push-bypass=false"}} {
		writes = s.writes
		if out, err = ruleset(t, args...); err == nil || !strings.Contains(err.Error(), "was saved, but without --confirm-push-bypass") || !strings.Contains(out, "d ruleset rs_") || s.writes != writes+1 {
			t.Fatalf("%v on an API without the setting: %q %v", args, out, err)
		}
	}

	for _, command := range []string{"create", "edit"} {
		help, err := execute(t, "ruleset", command, "--help")
		if err != nil || !strings.Contains(help, "--confirm-push-bypass ") || !strings.Contains(help, "--confirm-push-bypass=false\n") {
			t.Fatalf("%s --help does not list --confirm-push-bypass and an example of turning it off: %v\n%s", command, err, help)
		}
	}
}
