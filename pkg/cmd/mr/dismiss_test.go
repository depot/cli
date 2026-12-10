package mr

import (
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func TestDismissReviewSendsTheReasonAndConfirmsTheDismissal(t *testing.T) {
	head := checkout(t)
	mux := apiServer(t)
	getRPC(t, mux, fixture(head), "feature")
	var refusal connect.Code
	state := code.Review_STATE_DISMISSED
	calls := 0
	user := &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "user_1"}
	dismissal := &code.ReviewDismissal{DismissedBy: user, Reason: "Stale"}
	rpc(t, mux, codev1beta2connect.MergeRequestReviewServiceDismissReviewProcedure, func(req *code.DismissReviewRequest) (*code.DismissReviewResponse, error) {
		calls++
		if req.MergeRequestId != "mr_1" || req.ReviewId != "rev_1" || req.Reason != "Stale" {
			t.Errorf("wrong dismissal: %v", req)
		}
		if refusal != 0 {
			return nil, connect.NewError(refusal, fmt.Errorf("refused"))
		}
		return &code.DismissReviewResponse{Review: &code.Review{Id: req.ReviewId, MergeRequestId: req.MergeRequestId, State: state, Verdict: code.Review_VERDICT_REQUEST_CHANGES,
			Reviewer: user, Dismissal: dismissal}}, nil
	})
	for _, args := range [][]string{{}, {"feature"}, {"--head", "feature"}, {"--id", "mr_1"}} {
		out, err := execute(t, append([]string{"dismiss-review", "rev_1", "--reason", "Stale"}, args...)...)
		if want := "Dismissed review rev_1 (request changes by user user_1)\n"; err != nil || out != want {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if out, err := execute(t, "dismiss-review", "rev_1", "--reason", "Stale", "--json"); err != nil || !strings.Contains(out, "STATE_DISMISSED") {
		t.Fatalf("%q %v", out, err)
	}
	dismissal = &code.ReviewDismissal{DismissedBy: &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "user_2"}, Reason: "Superseded"}
	if out, err := execute(t, "dismiss-review", "rev_1", "--reason", "Stale"); err != nil || out != "Review rev_1 was already dismissed by user user_2: Superseded\nYour reason was not recorded\n" {
		t.Fatalf("an earlier dismissal reported as this one: %q %v", out, err)
	}
	state = code.Review_STATE_SUBMITTED
	if out, err := execute(t, "dismiss-review", "rev_1", "--reason", "Stale"); err == nil || out != "" || !strings.Contains(err.Error(), "did not confirm") {
		t.Fatalf("unconfirmed dismissal reported as done: %q %v", out, err)
	}
	for code, want := range map[connect.Code]string{connect.CodeUnimplemented: "reviews are not enabled for this organization; nothing was dismissed", connect.CodePermissionDenied: "refused"} {
		refusal = code
		if out, err := execute(t, "dismiss-review", "rev_1", "--reason", "Stale"); connect.CodeOf(err) != code || out != "" || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %q %v", code, out, err)
		}
	}
	before := calls
	for _, args := range [][]string{{"rev_1"}, {"rev_1", "--reason", " "}, {" ", "--reason", "Stale"}, {"rev_1", "--reason", "Stale", "--id", "mr_1", "--head", "feature"}, {"rev_1", "feature", "--reason", "Stale", "--head", "feature"}, {"rev_1", "feature", "--reason", "Stale", "--id", "mr_1"}, {"rev_1", "feature", "extra", "--reason", "Stale"}, {"--reason", "Stale"}} {
		if out, err := execute(t, append([]string{"dismiss-review"}, args...)...); err == nil || out != "" {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
	if calls != before {
		t.Fatal("invalid input reached the API")
	}
}
