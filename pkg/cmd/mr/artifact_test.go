package mr

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	rpcpath "github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func report(n uint32) *code.MergeRequestArtifact {
	return &code.MergeRequestArtifact{Body: proto.String("# Results\n"), Summary: &code.MergeRequestArtifactSummary{
		Number: 7, Name: "Coverage", LatestVersion: 2, SelectedVersion: &code.MergeRequestArtifactVersion{Version: n, Url: "https://example.com/version", CommitOid: proto.String("abc")},
	}}
}

func TestArtifactPublish(t *testing.T) {
	mux := apiServer(t)
	getRPC(t, mux, fixture("tip"), "feature")
	oid := strings.Repeat("a", 40)
	rpc(t, mux, rpcpath.MergeRequestServiceCreateMergeRequestArtifactProcedure, func(r *code.CreateMergeRequestArtifactRequest) (*code.CreateMergeRequestArtifactResponse, error) {
		if r.RepositoryId != "repo" || r.MergeRequestId != "mr_1" || r.Name != "Coverage" || r.GetBody() != "# Results\n" || r.GetCommitOid() != oid || r.RequestId != "key" {
			t.Errorf("create: %v", r)
		}
		return &code.CreateMergeRequestArtifactResponse{Artifact: report(1)}, nil
	})
	out, err := execute(t, "artifact", "publish", "feature", "--name", "Coverage", "--create-only", "--commit", oid, "--request-id", "key", "--body-file", bodyFile(t, "# Results\n"))
	if err != nil || !strings.Contains(out, "https://example.com/version") {
		t.Fatalf("%q %v", out, err)
	}
	var first *code.UpdateMergeRequestArtifactRequest
	rpc(t, mux, rpcpath.MergeRequestServiceUpdateMergeRequestArtifactProcedure, func(r *code.UpdateMergeRequestArtifactRequest) (*code.UpdateMergeRequestArtifactResponse, error) {
		if r.GetName() != "Coverage" || !r.AllowMissing || r.CommitOid != nil || r.ClearCommit || r.GetBody() != "updated" || r.RequestId == "" {
			t.Errorf("upsert: %v", r)
		}
		if first == nil {
			first = r
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("lost response"))
		}
		if !proto.Equal(first, r) {
			t.Error("retry changed the request")
		}
		return &code.UpdateMergeRequestArtifactResponse{Artifact: report(2)}, nil
	})
	out, err = executeIn(t, "updated", "artifact", "publish", "feature", "--name", "Coverage", "--body-file", "-", "-o", "json")
	var msg code.UpdateMergeRequestArtifactResponse
	if err != nil || protojson.Unmarshal([]byte(out), &msg) != nil || !proto.Equal(msg.Artifact, report(2)) {
		t.Fatalf("%q %v", out, err)
	}
}

func TestArtifactReadsAndDeleteByID(t *testing.T) {
	mux := apiServer(t)
	rpc(t, mux, rpcpath.MergeRequestServiceGetMergeRequestProcedure, func(r *code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		if r.GetMergeRequestId() != "mr_1" {
			t.Errorf("lookup: %v", r)
		}
		return &code.GetMergeRequestResponse{MergeRequest: fixture("tip")}, nil
	})
	rpc(t, mux, rpcpath.MergeRequestServiceListMergeRequestArtifactsProcedure, func(r *code.ListMergeRequestArtifactsRequest) (*code.ListMergeRequestArtifactsResponse, error) {
		if r.GetCommit() != "current" || r.PageToken != "page" {
			t.Errorf("list: %v", r)
		}
		return &code.ListMergeRequestArtifactsResponse{Artifacts: []*code.MergeRequestArtifactSummary{report(1).Summary}, NextPageToken: "more"}, nil
	})
	out, err := executeWithoutRepo(t, "artifact", "list", "--id", "mr_1", "--commit", "current", "--page-token", "page")
	if err != nil || !strings.Contains(out, "latest v2") || !strings.Contains(out, "v1  abc") || !strings.Contains(out, "--page-token more") {
		t.Fatalf("%q %v", out, err)
	}
	rpc(t, mux, rpcpath.MergeRequestServiceGetMergeRequestArtifactProcedure, func(r *code.GetMergeRequestArtifactRequest) (*code.GetMergeRequestArtifactResponse, error) {
		if r.Number != 7 {
			t.Errorf("view: %v", r)
		}
		n := uint32(2)
		if r.Version != nil {
			n = *r.Version
		}
		return &code.GetMergeRequestArtifactResponse{Artifact: report(n), Versions: []*code.MergeRequestArtifactVersion{report(2).Summary.SelectedVersion}}, nil
	})
	out, err = executeWithoutRepo(t, "artifact", "view", "7", "--id", "mr_1", "--version", "1", "--history")
	if err != nil || !strings.Contains(out, "v1  abc") || !strings.Contains(out, "# Results") || !strings.Contains(out, "v2  abc") {
		t.Fatalf("%q %v", out, err)
	}
	out, err = executeWithoutRepo(t, "artifact", "view", "7", "--id", "mr_1", "--json")
	var msg code.GetMergeRequestArtifactResponse
	if err != nil || protojson.Unmarshal([]byte(out), &msg) != nil || !proto.Equal(msg.Artifact, report(2)) {
		t.Fatalf("%q %v", out, err)
	}
	rpc(t, mux, rpcpath.MergeRequestServiceDeleteMergeRequestArtifactProcedure, func(r *code.DeleteMergeRequestArtifactRequest) (*code.DeleteMergeRequestArtifactResponse, error) {
		if r.GetNumber() != 7 || r.RepositoryId != "repo" || r.MergeRequestId != "mr_1" || r.GetExpectedVersion() != 2 {
			t.Errorf("delete: %v", r)
		}
		return &code.DeleteMergeRequestArtifactResponse{}, nil
	})
	out, err = executeWithoutRepo(t, "artifact", "delete", "7", "--id", "mr_1", "--expected-version", "2", "--json")
	if err != nil || strings.TrimSpace(out) != "{}" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestArtifactWriteRefusals(t *testing.T) {
	for c, hint := range map[connect.Code]string{connect.CodePermissionDenied: "permissions", connect.CodeAborted: "latest version"} {
		t.Run(c.String(), func(t *testing.T) {
			mux := apiServer(t)
			getRPC(t, mux, fixture("tip"), "feature")
			calls := 0
			rpc(t, mux, rpcpath.MergeRequestServiceUpdateMergeRequestArtifactProcedure, func(r *code.UpdateMergeRequestArtifactRequest) (*code.UpdateMergeRequestArtifactResponse, error) {
				calls++
				if r.GetExpectedVersion() != 1 || r.AllowMissing {
					t.Errorf("guard: %v", r)
				}
				return nil, connect.NewError(c, errors.New("refused"))
			})
			_, err := executeIn(t, "results", "artifact", "publish", "feature", "--name", "report", "--body-file", "-", "--expected-version", "1")
			if calls != 1 || connect.CodeOf(err) != c || !strings.Contains(err.Error(), hint) {
				t.Fatalf("%d calls: %v", calls, err)
			}
		})
	}
}

func TestArtifactInvalidInput(t *testing.T) {
	for _, tc := range []struct{ args, hint string }{
		{"publish --name report --body-file missing.md", "failed to read --body-file"},
		{"publish --name report --body-file - --clear-commit --commit abc", "if any flags"},
		{"publish --name report", "body-file"},
		{"view 0", "positive"},
		{"delete 1 --expected-version 0", "positive"},
		{"list -o xml", "--output"},
	} {
		_, err := executeIn(t, "", append([]string{"artifact"}, strings.Fields(tc.args)...)...)
		if err == nil || !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("%s: %v", tc.args, err)
		}
	}
}

func TestArtifactBranchWritesRequireOpenMR(t *testing.T) {
	for _, state := range []code.MergeRequest_State{code.MergeRequest_STATE_CLOSED, code.MergeRequest_STATE_MERGED} {
		t.Run(stateName(state), func(t *testing.T) {
			mux := apiServer(t)
			mr := fixture("tip")
			mr.State = state
			getRPC(t, mux, mr, "feature")
			for _, args := range [][]string{{"artifact", "publish", "feature", "--name", "report", "--body-file", "-"}, {"artifact", "delete", "7", "feature"}} {
				_, err := executeIn(t, "report", args...)
				if err == nil || !strings.Contains(err.Error(), "is "+stateName(state)+", not open") {
					t.Errorf("%v: %v", args, err)
				}
			}
		})
	}
}
