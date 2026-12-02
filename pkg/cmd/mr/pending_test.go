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
	deleted  []string
	discards int
	// off answers the review service as an organization without reviews. older has no discard method, and legacy
	// has one yet posts every comment for everyone.
	off, legacy, older bool
	refusal            connect.Code
	// strict is how the API answers a discard of a review ID it does not have, when not with success.
	strict connect.Code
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
	rpc(t, mux, codev1beta2connect.MergeRequestServiceCreateMergeRequestCommentProcedure, func(req *code.CreateMergeRequestCommentRequest) (*code.CreateMergeRequestCommentResponse, error) {
		c := &code.MergeRequestComment{Id: fmt.Sprintf("c_%d", len(s.comments)+1), MergeRequestId: req.MergeRequestId, Body: req.Body, Anchor: req.Anchor, CreatedAt: timestamppb.Now()}
		if req.PendingReview && !s.legacy {
			if s.review == nil {
				s.review = &code.Review{Id: "rev_p", MergeRequestId: req.MergeRequestId, State: code.Review_STATE_PENDING}
			}
			s.review.LineCommentCount++
			c.Pending, c.ReviewId = true, s.review.Id
		}
		s.comments = append(s.comments, c)
		return &code.CreateMergeRequestCommentResponse{Comment: c}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeRequestServiceDeleteMergeRequestCommentProcedure, func(req *code.DeleteMergeRequestCommentRequest) (*code.DeleteMergeRequestCommentResponse, error) {
		s.deleted = append(s.deleted, req.CommentId)
		return &code.DeleteMergeRequestCommentResponse{}, nil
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
		case s.older:
			return nil, connect.NewError(connect.CodeUnknown, fmt.Errorf("Route POST:/depot.code.v1beta2.MergeRequestReviewService/DiscardPendingReview not found"))
		case req.ReviewId == probeReviewID && s.strict != 0:
			return nil, connect.NewError(s.strict, fmt.Errorf("refused"))
		case req.ReviewId == probeReviewID:
			return &code.DiscardPendingReviewResponse{}, nil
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
	// An API that refuses an unknown review ID still holds pending reviews; one that refuses the caller does not get the text.
	for _, s.strict = range []connect.Code{connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeFailedPrecondition} {
		if out, _, err := both(t, s.inline("--pending")...); err != nil || !strings.HasPrefix(out, "Added comment ") {
			t.Fatalf("%s: %q %v", s.strict, out, err)
		}
	}
	s.strict = connect.CodePermissionDenied
	if out, _, err := both(t, s.inline("--pending")...); connect.CodeOf(err) != connect.CodePermissionDenied || out != "" || len(s.comments) != 5 {
		t.Fatalf("%q %v", out, err)
	}
	s.strict, s.comments, s.review.LineCommentCount = 0, s.comments[:2], 2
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

	// An API that lists reviews but predates pending ones is never sent the comment, which it would post for everyone.
	s.off, s.older = false, true
	out, _, err := both(t, s.inline("--pending")...)
	if err == nil || out != "" || !strings.Contains(err.Error(), "this API does not hold pending reviews; nothing was added") || len(s.comments) != 0 {
		t.Fatalf("%q %v %v", out, err, s.comments)
	}
	// One that still posts it is asked to take it back.
	s.older, s.legacy = false, true
	out, _, err = both(t, s.inline("--pending")...)
	if err == nil || out != "" || !strings.Contains(err.Error(), "does not hold pending reviews; the comment it posted was deleted again") || len(s.deleted) != 1 || s.deleted[0] != "c_1" {
		t.Fatalf("%q %v %v", out, err, s.deleted)
	}

	s.legacy, s.comments = false, nil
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
