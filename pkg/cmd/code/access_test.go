package code

import (
	"encoding/json"
	"strings"
	"testing"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func TestRepositoryAccess(t *testing.T) {
	mux := readServer(t)
	stored := code.ActionsAccessLevel_ACTIONS_ACCESS_LEVEL_NONE
	readRPC(t, mux, codev1beta2connect.MergeRequestServiceGetRepositoryReviewSettingsProcedure, func(req *code.GetRepositoryReviewSettingsRequest) *code.GetRepositoryReviewSettingsResponse {
		if req.RepositoryId != "repo1" {
			t.Errorf("unexpected repository %q", req.RepositoryId)
		}
		return &code.GetRepositoryReviewSettingsResponse{ActionsAccessLevel: &stored}
	})
	readRPC(t, mux, codev1beta2connect.MergeRequestServiceUpdateRepositoryReviewSettingsProcedure, func(req *code.UpdateRepositoryReviewSettingsRequest) *code.UpdateRepositoryReviewSettingsResponse {
		if req.RepositoryId != "repo1" || req.CiCanCreateMergeRequests != nil {
			t.Errorf("unexpected update %v", req)
		}
		stored = req.GetActionsAccessLevel()
		return &code.UpdateRepositoryReviewSettingsResponse{ActionsAccessLevel: &stored}
	})
	run := func(args ...string) (string, error) {
		return execute(t, append([]string{"repo", "access", "--repo", "repo1", "--org", "test-org", "--token", "test-token"}, args...)...)
	}

	if out, err := run(); err != nil || out != "none\n" {
		t.Fatalf("read: %q %v", out, err)
	}
	if out, err := run("organization"); err != nil || out != "organization\n" {
		t.Fatalf("set: %q %v", out, err)
	}
	out, err := run("-o", "json")
	var got map[string]string
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["actionsAccessLevel"] != "ACTIONS_ACCESS_LEVEL_ORGANIZATION" {
		t.Fatalf("json: %q %v", out, err)
	}
	if _, err := run("everyone"); err == nil || !strings.Contains(err.Error(), "use none or organization") {
		t.Fatalf("expected an unknown-level error, got %v", err)
	}
}
