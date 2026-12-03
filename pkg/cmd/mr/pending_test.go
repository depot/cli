package mr

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// pendingServer holds one reviewer's pending review, the way an API with pending reviews does.
type pendingServer struct {
	head     string
	comments []*code.MergeRequestComment
	review   *code.Review
	submits  []*code.SubmitReviewRequest
	discards int
	// off answers the review service as an organization without reviews. older has no method for pending comments,
	// and unconfirmed returns a comment that is not marked pending.
	off, older, unconfirmed bool
	refusal                 connect.Code
}

func newPendingServer(t *testing.T) *pendingServer {
	t.Helper()
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	s := &pendingServer{head: strings.Repeat("a", 40)}
	unavailable := connect.NewError(connect.CodeUnimplemented, fmt.Errorf("Reviews are not available for this organization"))
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: fixture(s.head), Comments: s.comments}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceListReviewsProcedure, func(*code.ListReviewsRequest) (*code.ListReviewsResponse, error) {
		if s.off {
			return nil, unavailable
		}
		return &code.ListReviewsResponse{PendingReview: s.review}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceAddPendingReviewCommentProcedure, func(req *code.AddPendingReviewCommentRequest) (*code.AddPendingReviewCommentResponse, error) {
		switch {
		case s.off:
			return nil, unavailable
		case s.older:
			return nil, connect.NewError(connect.CodeUnknown, fmt.Errorf("Route POST:/depot.code.v1beta2.MergeRequestReviewService/AddPendingReviewComment not found"))
		}
		if s.review == nil {
			s.review = &code.Review{Id: "rev_p", MergeRequestId: req.MergeRequestId, State: code.Review_STATE_PENDING}
		}
		s.review.LineCommentCount++
		c := &code.MergeRequestComment{Id: fmt.Sprintf("c_%d", len(s.comments)+1), MergeRequestId: req.MergeRequestId, Body: req.Body, Anchor: req.Anchor, CreatedAt: timestamppb.Now(), Pending: !s.unconfirmed, ReviewId: s.review.Id}
		s.comments = append(s.comments, c)
		return &code.AddPendingReviewCommentResponse{Comment: c}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestServiceCreateMergeRequestCommentProcedure, func(*code.CreateMergeRequestCommentRequest) (*code.CreateMergeRequestCommentResponse, error) {
		t.Error("a pending comment went to the method that posts for everyone")
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("posted"))
	})
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceSubmitReviewProcedure, func(req *code.SubmitReviewRequest) (*code.SubmitReviewResponse, error) {
		s.submits = append(s.submits, req)
		if s.refusal != 0 {
			return nil, connect.NewError(s.refusal, fmt.Errorf("refused"))
		}
		sent := &code.Review{Id: "rev_new", MergeRequestId: req.MergeRequestId, HeadOid: req.ExpectedHeadOid, Verdict: req.Verdict, Body: req.Body, State: code.Review_STATE_SUBMITTED}
		if req.PendingReviewId != "" {
			sent.Id, sent.LineCommentCount = req.PendingReviewId, 2
			s.review = nil
		}
		return &code.SubmitReviewResponse{Review: sent}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceDiscardPendingReviewProcedure, func(req *code.DiscardPendingReviewRequest) (*code.DiscardPendingReviewResponse, error) {
		switch {
		case s.off:
			return nil, unavailable
		case s.review == nil || req.ReviewId != s.review.Id || req.MergeRequestId != "mr_1":
			t.Errorf("wrong discard: %v", req)
		}
		s.discards++
		s.review = nil
		return &code.DiscardPendingReviewResponse{}, nil
	})
	return s
}

// both runs a command without a checkout and returns standard output and standard error apart.
func both(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := NewCmdMR()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append(args, "--org", "test-org", "--token", "local-test-token"))
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func (s *pendingServer) inline(extra ...string) []string {
	return append([]string{"comment", "--id", "mr_1", "--body", "Check this", "--path", "main.go", "--side", "new", "--line", "3", "--head-oid", s.head, "--base-oid", ""}, extra...)
}

func TestPendingCommentsStayWithTheirAuthorUntilSubmitted(t *testing.T) {
	s := newPendingServer(t)
	for i, want := range []string{"c_1", "c_2"} {
		out, _, err := both(t, s.inline("--pending")...)
		if err != nil || !strings.HasPrefix(out, "Added comment "+want+" to your pending review of mr_1; only you see it") || s.review.LineCommentCount != int32(i+1) {
			t.Fatalf("%q %v %v", out, err, s.review)
		}
	}
	out, _, err := both(t, "threads", "--id", "mr_1", "--pending")
	if err != nil || strings.Count(out, "main.go:3  unresolved, in your pending review") != 2 || strings.Contains(out, "Conversation") {
		t.Fatalf("%q %v", out, err)
	}
	if out, _, err = both(t, "reviews", "--id", "mr_1"); err != nil || !strings.HasPrefix(out, "Your pending review: rev_p, 2 line comments, seen only by you\n") {
		t.Fatalf("%q %v", out, err)
	}

	// A review sent without --pending leaves the pending one alone and says so.
	out, note, err := both(t, "review", "--id", "mr_1", "--comment", "--body", "Separate")
	if err != nil || !strings.Contains(out, "(review rev_new)") || !strings.Contains(note, "Your pending review (2 line comments) was not submitted with it") || s.submits[0].PendingReviewId != "" || s.review == nil {
		t.Fatalf("%q %q %v", out, note, err)
	}

	// Line comments stand in for the summary.
	out, note, err = both(t, "review", "--id", "mr_1", "--request-changes", "--pending")
	want := "Requested changes on mr_1 at " + s.head + " with 2 line comments (review rev_p)\n"
	if err != nil || out != want || note != "" || s.submits[1].PendingReviewId != "rev_p" || s.submits[1].Body != "" || s.review != nil {
		t.Fatalf("%q %q %v %v", out, note, err, s.submits)
	}
	if out, _, err = both(t, "review", "--id", "mr_1", "--approve", "--pending"); err == nil || out != "" || !strings.Contains(err.Error(), "you have no pending review of mr_1") || len(s.submits) != 2 {
		t.Fatalf("%q %v", out, err)
	}
	// After an uncertain response the review is no longer listed as pending, so the repeat names it.
	if out, _, err = both(t, "review", "--id", "mr_1", "--request-changes", "--pending-review-id", "rev_p", "--expected-head-oid", s.head); err != nil || out != want || s.submits[2].PendingReviewId != "rev_p" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestPendingReviewFailuresWriteNothingTheyDoNotSay(t *testing.T) {
	s := newPendingServer(t)
	if out, _, err := both(t, "comment", "--id", "mr_1", "--body", "General", "--pending"); err == nil || out != "" || !strings.Contains(err.Error(), "--pending takes an inline comment") || len(s.comments) != 0 {
		t.Fatalf("%q %v", out, err)
	}
	s.off = true
	for _, args := range [][]string{s.inline("--pending"), {"review", "--id", "mr_1", "--approve", "--pending"}, {"discard-review", "--id", "mr_1"}} {
		out, _, err := both(t, args...)
		if err == nil || out != "" || connect.CodeOf(err) != connect.CodeUnimplemented || !strings.Contains(err.Error(), "reviews are not enabled for this organization") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if len(s.comments) != 0 || len(s.submits) != 0 || s.discards != 0 {
		t.Fatalf("an organization without reviews was written to: %v %v", s.comments, s.submits)
	}

	// An API that lists reviews but predates pending ones has no method to send the comment to, so nothing is posted.
	s.off, s.older = false, true
	out, _, err := both(t, s.inline("--pending")...)
	if err == nil || out != "" || !strings.Contains(err.Error(), "this API does not hold pending reviews; nothing was added") || len(s.comments) != 0 {
		t.Fatalf("%q %v %v", out, err, s.comments)
	}
	// A reply that does not say the comment is pending is not reported as one.
	s.older, s.unconfirmed = false, true
	if out, _, err = both(t, s.inline("--pending")...); err == nil || out != "" || !strings.Contains(err.Error(), "API did not confirm the pending comment") {
		t.Fatalf("%q %v", out, err)
	}
	s.unconfirmed, s.comments = false, nil
	s.review = &code.Review{Id: "rev_p", MergeRequestId: "mr_1", State: code.Review_STATE_PENDING}
	if out, _, err = both(t, "review", "--id", "mr_1", "--comment", "--pending"); err == nil || out != "" || !strings.Contains(err.Error(), "your pending review has no line comments") || len(s.submits) != 0 {
		t.Fatalf("%q %v", out, err)
	}
	s.review.LineCommentCount, s.refusal = 1, connect.CodeUnavailable
	if out, _, err = both(t, "review", "--id", "mr_1", "--comment", "--pending"); err == nil || out != "" || !strings.Contains(err.Error(), "repeat the command with --pending-review-id rev_p --request-key ") || !strings.Contains(err.Error(), " --expected-head-oid "+s.head) {
		t.Fatalf("%q %v", out, err)
	}
	s.review.MergeRequestId = "mr_2"
	if out, _, err = both(t, "discard-review", "--id", "mr_1"); err == nil || out != "" || s.discards != 0 {
		t.Fatalf("discarded another merge request's review: %q %v", out, err)
	}
}

func TestDiscardReviewDeletesOnlyAPendingReview(t *testing.T) {
	s := newPendingServer(t)
	out, note, err := both(t, "discard-review", "--id", "mr_1")
	if err != nil || out != "" || note != "No pending review\n" || s.discards != 0 {
		t.Fatalf("%q %q %v", out, note, err)
	}
	s.review = &code.Review{Id: "rev_p", MergeRequestId: "mr_1", State: code.Review_STATE_PENDING, LineCommentCount: 1}
	if out, _, err = both(t, "discard-review", "--id", "mr_1"); err != nil || out != "Discarded your pending review of mr_1 (1 line comment deleted)\n" || s.discards != 1 {
		t.Fatalf("%q %v", out, err)
	}
}

func TestActorNamesCoverActorsThatAreNotPeople(t *testing.T) {
	for kind, want := range map[code.MergeRequestActor_Kind]string{
		code.MergeRequestActor_KIND_CI_JOB: "ci job x", code.MergeRequestActor_KIND_ORGANIZATION_TOKEN: "organization token x", code.MergeRequestActor_KIND_APP: "app x",
	} {
		if got := actorName(&code.MergeRequestActor{Kind: kind, Id: "x"}); got != want {
			t.Fatalf("%s printed %q", kind, got)
		}
	}
	if got := reviewerName(&code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_CI_JOB, Id: "ci.yml", DisplayName: "CI"}); got != "CI (ci job ci.yml)" {
		t.Fatalf("%q", got)
	}
}
