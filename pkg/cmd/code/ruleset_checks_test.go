package code

import (
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func checksAPI(t *testing.T, res *code.ListRepositoryCheckNamesResponse) *rulesetAPI {
	t.Helper()
	s := &rulesetAPI{}
	handle(t, readServer(t), s, codev1beta2connect.RulesetServiceListRepositoryCheckNamesProcedure, func(req *code.ListRepositoryCheckNamesRequest) (*code.ListRepositoryCheckNamesResponse, error) {
		if req.RepositoryId != "repo1" {
			t.Errorf("asked about repository %q", req.RepositoryId)
		}
		return res, nil
	})
	return s
}

func TestRulesetChecksListsEachCheckUnderItsFlag(t *testing.T) {
	check := func(context string, source code.RequiredStatusChecksRule_StatusCheck_Source) *code.RequiredStatusChecksRule_StatusCheck {
		return &code.RequiredStatusChecksRule_StatusCheck{Context: context, Source: source}
	}
	checksAPI(t, &code.ListRepositoryCheckNamesResponse{Checks: []*code.RequiredStatusChecksRule_StatusCheck{
		check("CI", code.RequiredStatusChecksRule_StatusCheck_SOURCE_WORKFLOW),
		check("CI / Test", code.RequiredStatusChecksRule_StatusCheck_SOURCE_JOB),
		check("Security\x1b[31m", code.RequiredStatusChecksRule_StatusCheck_SOURCE_AGENT_CHECK),
		check("lint", code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED),
		check("old", code.RequiredStatusChecksRule_StatusCheck_SOURCE_UNSPECIFIED),
		check("later", 99),
	}})
	want := "--require-check\tCI\n--require-job\tCI / Test\n--require-agent-check\tSecurity [31m\n--require-reported-check\tlint\n--require-check\told\nunknown-kind\tlater\n"
	if out, err := ruleset(t, "checks"); err != nil || out != want {
		t.Fatalf("%q %v\nwant %q", out, err, want)
	}
	if out, err := ruleset(t, "check-names"); err != nil || out != want {
		t.Fatalf("alias: %q %v", out, err)
	}
}

func TestRulesetChecksJSONAlwaysHasBothFields(t *testing.T) {
	type listed struct {
		Checks     *[]struct{ Context, Source string } `json:"checks"`
		Incomplete *bool                               `json:"incomplete"`
	}
	read := func() listed {
		t.Helper()
		out, err := ruleset(t, "checks", "--output", "json")
		var got listed
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Checks == nil || got.Incomplete == nil {
			t.Fatalf("%q %v", out, err)
		}
		return got
	}
	checksAPI(t, &code.ListRepositoryCheckNamesResponse{})
	if got := read(); len(*got.Checks) != 0 || *got.Incomplete {
		t.Fatalf("empty: %+v", got)
	}
	if out, err := ruleset(t, "checks"); err != nil || out != "" {
		t.Fatalf("empty text: %q %v", out, err)
	}
	checksAPI(t, &code.ListRepositoryCheckNamesResponse{Incomplete: true, Checks: []*code.RequiredStatusChecksRule_StatusCheck{
		{Context: "CI / Test", Source: code.RequiredStatusChecksRule_StatusCheck_SOURCE_JOB}, {Context: "old"},
	}})
	got := read()
	if !*got.Incomplete || len(*got.Checks) != 2 || (*got.Checks)[0].Context != "CI / Test" || (*got.Checks)[0].Source != "SOURCE_JOB" || (*got.Checks)[1].Source != "SOURCE_WORKFLOW" {
		t.Fatalf("%+v", got)
	}
}

func TestRulesetChecksRefusalsAndAnAPIWithoutRulesets(t *testing.T) {
	s := checksAPI(t, &code.ListRepositoryCheckNamesResponse{})
	for _, refusal := range []connect.Code{connect.CodePermissionDenied, connect.CodeUnimplemented} {
		s.refusal = refusal
		out, err := ruleset(t, "checks")
		named := err != nil && strings.Contains(err.Error(), "this API cannot list the checks a repository ran, or rulesets are not enabled for this organization; nothing was listed")
		if connect.CodeOf(err) != refusal || out != "" || named != (refusal == connect.CodeUnimplemented) {
			t.Errorf("%s: %q %v", refusal, out, err)
		}
	}
	if _, err := ruleset(t, "checks", "extra"); err == nil {
		t.Error("an argument was accepted")
	}
}

func TestRulesetCreateHelpPointsAtChecks(t *testing.T) {
	if long := newRulesetCreate().Long; !strings.Contains(long, "`depot code ruleset checks`") {
		t.Fatalf("create help does not name the command:\n%s", long)
	}
}
