package mr

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"github.com/spf13/viper"
)

var linkOfMR1 = linkTo("mr_1")

func linkable(head string, state code.MergeRequest_State) *code.MergeRequest {
	mr := fixture(head)
	mr.State = state
	return mr
}

// linkServer answers every RPC a command on one merge request makes, and returns the state that merge request is in.
func linkServer(t *testing.T, head string, overlaps *code.MergeRequestOverlaps) *code.MergeRequest_State {
	t.Helper()
	mux := apiServer(t)
	state := code.MergeRequest_STATE_OPEN
	rpc(t, mux, codev1beta2connect.MergeRequestServiceCreateMergeRequestProcedure, func(*code.CreateMergeRequestRequest) (*code.CreateMergeRequestResponse, error) {
		return &code.CreateMergeRequestResponse{MergeRequest: linkable(head, state), Overlaps: overlaps}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: linkable(head, state)}, nil
	})
	updateRPC(t, mux, func(req *code.UpdateMergeRequestRequest) *code.MergeRequest {
		if req.State != code.MergeRequest_STATE_UNSPECIFIED {
			state = req.State
		}
		return linkable(head, state)
	})
	rpc(t, mux, codev1beta2connect.MergeRequestServiceMergeMergeRequestProcedure, func(*code.MergeMergeRequestRequest) (*code.MergeMergeRequestResponse, error) {
		mr := linkable(head, code.MergeRequest_STATE_MERGED)
		mr.MergeCommitOid = strings.Repeat("a", 40)
		return &code.MergeMergeRequestResponse{MergeRequest: mr}, nil
	})
	return &state
}

func TestCommandsOnOneMergeRequestShowItsWebURL(t *testing.T) {
	head := checkout(t)
	state := linkServer(t, head, nil)
	for _, args := range [][]string{
		{"create", "--title", "Test change"}, {"view"}, {"view", "--id", "mr_1"}, {"edit", "--title", "Test change"},
		{"close"}, {"reopen", "--id", "mr_1"}, {"merge"},
	} {
		before := code.MergeRequest_STATE_OPEN
		if args[0] == "reopen" {
			before = code.MergeRequest_STATE_CLOSED
		}
		*state = before
		out, err := execute(t, args...)
		want := linkLine("mr_1")
		if args[0] == "create" {
			want = "\n" + linkOfMR1 + "\n"
		}
		if err != nil || strings.Count(out, linkOfMR1) != 1 || !strings.Contains(out, want) {
			t.Errorf("%v: %q %v", args, out, err)
		}
		*state = before
		out, err = execute(t, append(args, "--json")...)
		var got struct {
			MergeRequest struct{ ID, WebURL string }
		}
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.MergeRequest.ID != "mr_1" || got.MergeRequest.WebURL != linkOfMR1 {
			t.Errorf("%v --json: %q %v", args, out, err)
		}
	}
}

func TestCreatePrintsTheWebURLLastAfterOverlaps(t *testing.T) {
	head := checkout(t)
	linkServer(t, head, &code.MergeRequestOverlaps{MergeRequests: []*code.MergeRequestOverlap{{MergeRequestId: "mr2", Title: "Other", HeadRef: "other", BaseRef: "main", Paths: []string{"a.go"}}}})
	out, err := execute(t, "create", "--title", "Test change", "--body", "Description")
	if err != nil || !strings.Contains(out, "mr2") || !strings.HasSuffix(out, "\n\n"+linkOfMR1+"\n") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestListJSONHasAWebURLPerRowAndKeepsItsKeyOrder(t *testing.T) {
	second := linkable("abc", code.MergeRequest_STATE_OPEN)
	second.Id, second.Title = "mr_2", "<b> & \"quoted\""
	unroutable := fixture("abc")
	unroutable.Id = "mr/3"
	listRPC(t, &code.ListMergeRequestsResponse{MergeRequests: []*code.MergeRequest{linkable("abc", code.MergeRequest_STATE_OPEN), second, unroutable}, NextPageToken: "next"})
	out, err := execute(t, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		MergeRequests []struct{ ID, Title, WebURL string }
		NextPageToken string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.MergeRequests) != 3 || got.NextPageToken != "next" {
		t.Fatalf("%q %v", out, err)
	}
	rows := got.MergeRequests
	if rows[0].WebURL != linkOfMR1 || rows[1].WebURL != linkTo("mr_2") || rows[1].Title != second.Title {
		t.Errorf("unexpected rows: %s", out)
	}
	// An ID the dashboard cannot route gets no address rather than a broken one.
	if rows[2].ID != "mr/3" || rows[2].WebURL != "" || strings.Count(out, "webUrl") != 2 {
		t.Errorf("unroutable row: %s", out)
	}
	if id, title, link := strings.Index(out, `"id"`), strings.Index(out, `"title"`), strings.Index(out, `"webUrl"`); id < 0 || id > title || title > link || link > strings.Index(out, `"nextPageToken"`) {
		t.Errorf("key order changed: %s", out)
	}
	if plain, err := execute(t, "list"); err != nil || strings.Contains(plain, "https://") {
		t.Errorf("plain rows changed: %q %v", plain, err)
	}
}

func TestWebURLNamesTheTokensOrganizationWhenNoneIsSelected(t *testing.T) {
	for _, viewerOrg := range []string{"test-org", ""} {
		mux := apiServer(t)
		asked := 0
		orgless(t, mux, codev1beta2connect.MergeRequestServiceGetViewerProcedure, func(*code.GetViewerRequest) (*code.GetViewerResponse, error) {
			asked++
			return &code.GetViewerResponse{OrgId: viewerOrg}, nil
		})
		orgless(t, mux, codev1beta2connect.MergeRequestServiceListMergeRequestsProcedure, func(*code.ListMergeRequestsRequest) (*code.ListMergeRequestsResponse, error) {
			open := code.MergeRequest_STATE_OPEN
			return &code.ListMergeRequestsResponse{MergeRequests: []*code.MergeRequest{linkable("abc", open), linkable("abc", open)}}, nil
		})
		viper.Set("org_id", "")
		t.Cleanup(viper.Reset)
		t.Setenv("DEPOT_TOKEN", "local-test-token")
		cmd := NewCmdMR()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out, notes bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&notes)
		cmd.SetArgs([]string{"list", "--repo", "repo", "--json"})
		if err := cmd.Execute(); err != nil || !json.Valid(out.Bytes()) || asked != 1 {
			t.Fatalf("%q %v, asked %d times", out.String(), err, asked)
		}
		links, noted := strings.Count(out.String(), linkOfMR1), strings.Count(notes.String(), "pass --org")
		if (viewerOrg != "" && (links != 2 || noted != 0)) || (viewerOrg == "" && (links != 0 || noted != 1)) {
			t.Errorf("viewer org %q: %d links in %q, notes %q", viewerOrg, links, out.String(), notes.String())
		}
	}
}

func TestAWebURLFromTheAPIIsKept(t *testing.T) {
	o := &options{org: "test-org"}
	sent := `{"id":"mr_1","repositoryId":"repo","webUrl":"https://example.test/mr_1"}`
	if got := string(o.linked(NewCmdMR(), []byte(sent))); got != sent {
		t.Errorf("got %s", got)
	}
}

func TestViewPrintsTheWebURLAfterTheBranchLines(t *testing.T) {
	mr := fixture("abc")
	mr.HeadBranchDeleted = true
	getRPC(t, apiServer(t), mr, "feature")
	out, err := execute(t, "view", "feature")
	if err != nil || !strings.Contains(out, "Base: main\nHead branch deleted\n"+linkLine("mr_1")+"\nDescription\n") {
		t.Fatalf("%q %v", out, err)
	}
}
