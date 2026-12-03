package mr

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// reviewServer answers GetMergeRequest with current and records each SubmitReview; refusal, when set, fails the submit.
type reviewServer struct {
	current *code.MergeRequest
	seen    []*code.SubmitReviewRequest
	refusal connect.Code
	// older is an API from before line comments: it stores the review and drops them.
	older bool
}

func newReviewServer(t *testing.T, head string) *reviewServer {
	t.Helper()
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	s := &reviewServer{current: fixture(head)}
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: s.current}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceSubmitReviewProcedure, func(req *code.SubmitReviewRequest) (*code.SubmitReviewResponse, error) {
		s.seen = append(s.seen, req)
		if s.refusal != 0 {
			return nil, connect.NewError(s.refusal, fmt.Errorf("refused"))
		}
		review := &code.Review{Id: "rev_1", MergeRequestId: req.MergeRequestId, HeadOid: req.ExpectedHeadOid, Verdict: req.Verdict, Body: req.Body, State: code.Review_STATE_SUBMITTED}
		if !s.older {
			review.LineCommentCount = int32(len(req.LineComments))
		}
		return &code.SubmitReviewResponse{Review: review}, nil
	})
	return s
}

func TestReviewSubmitsEachVerdictAgainstTheHeadItSaw(t *testing.T) {
	head := strings.Repeat("a", 40)
	s := newReviewServer(t, head)
	for _, c := range []struct {
		flag    string
		verdict code.Review_Verdict
		body    string
		want    string
	}{
		{"--approve", code.Review_VERDICT_APPROVE, "", "Approved mr_1 at " + head + " (review rev_1)"},
		{"--request-changes", code.Review_VERDICT_REQUEST_CHANGES, "Please fix\nthis", "Requested changes on mr_1"},
		{"--comment", code.Review_VERDICT_COMMENT, "A note", "Commented on mr_1"},
	} {
		args := []string{"review", "--id", "mr_1", c.flag}
		if c.body != "" {
			args = append(args, "--body", c.body)
		}
		out, err := executeWithoutRepo(t, args...)
		if err != nil || !strings.Contains(out, c.want) {
			t.Fatalf("%s: %q, %v", c.flag, out, err)
		}
		req := s.seen[len(s.seen)-1]
		if req.MergeRequestId != "mr_1" || req.Verdict != c.verdict || req.Body != c.body || req.ExpectedHeadOid != head || !validRequestKey(req.RequestKey) {
			t.Fatalf("%s sent %v", c.flag, req)
		}
	}
	if s.seen[0].RequestKey == s.seen[1].RequestKey {
		t.Fatal("two submissions shared a generated request key")
	}
	out, err := executeWithoutRepo(t, "review", "--id", "mr_1", "--approve", "--request-key", "retry-1", "--json")
	if err != nil || !strings.Contains(out, "VERDICT_APPROVE") || s.seen[3].RequestKey != "retry-1" {
		t.Fatalf("%q, %v, %v", out, err, s.seen[3])
	}
}

func TestReviewNamesWhatHappenedWhenTheSubmitFails(t *testing.T) {
	head := strings.Repeat("a", 40)
	s := newReviewServer(t, head)
	args := []string{"review", "--id", "mr_1", "--request-changes", "--body", "Fix", "--request-key", "retry-1", "--expected-head-oid", head}
	for _, c := range []struct {
		code connect.Code
		want string
		hint bool
	}{
		{connect.CodeUnimplemented, "reviews are not enabled for this organization; nothing was submitted", false},
		{connect.CodeAborted, "head is no longer " + head, false},
		{connect.CodeUnavailable, "may not have been stored", true},
		{connect.CodePermissionDenied, "refused", false},
	} {
		s.refusal = c.code
		out, err := executeWithoutRepo(t, args...)
		if err == nil || out != "" || connect.CodeOf(err) != c.code || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %q, %v", c.code, out, err)
		}
		if hint := strings.Contains(err.Error(), "--request-key retry-1 --expected-head-oid "+head); hint != c.hint {
			t.Fatalf("%s: retry hint %v, want %v: %v", c.code, hint, c.hint, err)
		}
	}
	if len(s.seen) != 4 {
		t.Fatalf("a refused submit was retried or replaced: %d calls", len(s.seen))
	}
}

func TestReviewValidatesLocallyBeforeAnyCall(t *testing.T) {
	s := newReviewServer(t, strings.Repeat("a", 40))
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{}, "at least one of the flags"},
		{[]string{"--approve", "--comment"}, "none of the others can be"},
		{[]string{"--request-changes"}, "--body or --body-file is required"},
		{[]string{"--comment", "--body", "  "}, "--body or --body-file is required"},
		{[]string{"--approve", "--expected-head-oid", "HEAD"}, "--expected-head-oid must be"},
		{[]string{"--approve", "--request-key", "has space"}, "--request-key must contain"},
		{[]string{"--approve", "--request-key", strings.Repeat("k", 129)}, "--request-key must contain"},
	} {
		out, err := executeWithoutRepo(t, append([]string{"review", "--id", "mr_1"}, c.args...)...)
		if err == nil || out != "" || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: %q, %v", c.args, out, err)
		}
	}
	if len(s.seen) != 0 {
		t.Fatalf("invalid input reached the API: %v", s.seen)
	}
}

func TestReviewRefusesNonOpenRequestsButAllowsExplicitReplay(t *testing.T) {
	head := strings.Repeat("a", 40)
	s := newReviewServer(t, head)
	for _, state := range []code.MergeRequest_State{code.MergeRequest_STATE_CLOSED, code.MergeRequest_STATE_MERGED} {
		s.current.State = state
		for _, target := range [][]string{{"--id", "mr_1"}, {"feature"}} {
			args := append([]string{"review", "--approve"}, target...)
			for _, partial := range [][]string{nil, {"--request-key", "retry-1"}, {"--expected-head-oid", head}} {
				before := len(s.seen)
				out, err := execute(t, append(append([]string{}, args...), partial...)...)
				if err == nil || !strings.Contains(err.Error(), stateName(state)) || out != "" || len(s.seen) != before {
					t.Fatalf("new review of %s: %q, %v", state, out, err)
				}
			}
			out, err := execute(t, append(args, "--request-key", "retry-1", "--expected-head-oid", head)...)
			if err != nil || !strings.Contains(out, "rev_1") {
				t.Fatalf("explicit replay of %s: %q, %v", state, out, err)
			}
		}
	}
	if len(s.seen) != 4 {
		t.Fatalf("expected four explicit replays, got %d", len(s.seen))
	}
}

func TestReviewsListsHistoryWithoutCheckout(t *testing.T) {
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	unavailable, empty, next := false, false, "page3"
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceListReviewsProcedure, func(req *code.ListReviewsRequest) (*code.ListReviewsResponse, error) {
		if unavailable {
			return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("off"))
		}
		if req.MergeRequestId != "mr_1" || req.PageToken != "page2" || req.PageSize != 2 {
			t.Fatalf("wrong page: %v", req)
		}
		user := &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "user_1"}
		if empty {
			return &code.ListReviewsResponse{Standings: []*code.ReviewerStanding{{Reviewer: user, State: code.ReviewerStanding_STATE_APPROVED, ReviewId: "rev_2", HeadOid: "def"}}}, nil
		}
		return &code.ListReviewsResponse{Reviews: []*code.Review{
			{Id: "rev_1", MergeRequestId: "mr_1", Reviewer: user, Verdict: code.Review_VERDICT_REQUEST_CHANGES, State: code.Review_STATE_DISMISSED, Body: "Fix\x1b[31m", HeadOid: "abc", SubmittedAt: timestamppb.New(timestamppb.Now().AsTime()),
				Dismissal: &code.ReviewDismissal{DismissedBy: user, Reason: "Stale"}},
			{Id: "rev_2", MergeRequestId: "mr_1", Reviewer: user, Verdict: code.Review_VERDICT_APPROVE, State: code.Review_STATE_SUBMITTED, HeadOid: "def"},
		}, NextPageToken: next, Standings: []*code.ReviewerStanding{{Reviewer: user, State: code.ReviewerStanding_STATE_APPROVED, ReviewId: "rev_2", HeadOid: "def"}}}, nil
	})
	args := []string{"reviews", "--id", "mr_1", "--page-token", "page2", "--limit", "2"}
	out, err := executeWithoutRepo(t, args...)
	if err != nil || strings.ContainsRune(out, '\x1b') {
		t.Fatalf("%q, %v", out, err)
	}
	for _, want := range []string{"rev_1  request changes (dismissed)  user user_1  abc", "    dismissed by user user_1: Stale", "    Fix", "rev_2  approve  user user_1  def\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "Reviews:") {
		t.Fatalf("standing printed before the last page: %q", out)
	}
	next = ""
	if out, err = executeWithoutRepo(t, args...); err != nil || !strings.HasSuffix(out, "Reviews:\n  approved: user user_1\n") {
		t.Fatalf("%q, %v", out, err)
	}
	empty = true
	if out, err = executeWithoutRepo(t, args...); err != nil || out != "Reviews:\n  approved: user user_1\n" {
		t.Fatalf("an empty last page dropped the standing: %q, %v", out, err)
	}
	empty, next = false, "page3"
	if out, err = executeWithoutRepo(t, append(args, "--json")...); err != nil || !strings.Contains(out, "page3") {
		t.Fatalf("%q, %v", out, err)
	}
	if _, err = executeWithoutRepo(t, "reviews", "--id", "mr_1", "--limit", "0"); err == nil {
		t.Fatal("accepted --limit 0")
	}
	unavailable = true
	out, err = executeWithoutRepo(t, args...)
	if err == nil || out != "" || !strings.Contains(err.Error(), "reviews are not enabled for this organization") {
		t.Fatalf("%q, %v", out, err)
	}
}

// An API deployed before the review service answers its routes with a plain 404, not a Connect error.
func TestReviewCommandsNameAnAPIWithoutTheReviewService(t *testing.T) {
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: fixture(strings.Repeat("a", 40))}, nil
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"message":"Route POST:%s not found","error":"Not Found","statusCode":404}`, r.URL.Path)
	})
	for _, args := range [][]string{{"review", "--id", "mr_1", "--approve"}, {"reviews", "--id", "mr_1"}} {
		out, err := executeWithoutRepo(t, args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "reviews are not enabled for this organization") {
			t.Fatalf("%v: %q, %v", args, out, err)
		}
	}
}
