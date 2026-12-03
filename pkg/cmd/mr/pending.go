package mr

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

const pendingHelp = "add line comments to one with `depot mr comment --pending`"

// pendingReview reads the caller's own review that is not submitted yet. It is nil when they have none.
func (o *options) pendingReview(ctx context.Context, id string) (*code.Review, error) {
	response, err := api.NewMergeRequestReviewClient().ListReviews(ctx, request(o, &code.ListReviewsRequest{MergeRequestId: id, PageSize: 1}))
	if err != nil {
		return nil, err
	}
	pending := response.Msg.PendingReview
	if pending != nil && (pending.Id == "" || pending.MergeRequestId != id || pending.State != code.Review_STATE_PENDING) {
		return nil, fmt.Errorf("API returned a pending review that is not one of merge request %s", id)
	}
	return pending, nil
}

func lineComments(n int32) string {
	if n == 1 {
		return "1 line comment"
	}
	return fmt.Sprintf("%d line comments", n)
}

// pendingText is the line `depot mr reviews` ends with while the caller holds a pending review.
func pendingText(pending *code.Review) string {
	if pending == nil {
		return ""
	}
	return fmt.Sprintf("Your pending review: %s, %s, seen only by you\n  Submit it with `depot mr review --pending`, or discard it with `depot mr discard-review`\n", printable(pending.Id), lineComments(pending.LineCommentCount))
}

// addPending adds a line comment to the caller's pending review. The method exists only on an API that holds
// pending reviews, so one that does not refuses the call instead of posting the comment for everyone.
func (o *options) addPending(cmd *cobra.Command, mr *code.MergeRequest, text string, anchor *code.MergeRequestCommentAnchor) error {
	resp, err := api.NewMergeRequestReviewClient().AddPendingReviewComment(cmd.Context(), request(o, &code.AddPendingReviewCommentRequest{MergeRequestId: mr.Id, Body: text, Anchor: anchor}))
	switch {
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		return reviewsUnavailable(err, "nothing was added")
	case api.Unserved(err):
		return fmt.Errorf("this API does not hold pending reviews; nothing was added: %w", err)
	case err != nil:
		return err
	}
	c := resp.Msg.Comment
	if c == nil || c.Id == "" || c.MergeRequestId != mr.Id || !c.Pending || !sameCommentAnchor(c.Anchor, anchor) {
		return fmt.Errorf("API did not confirm the pending comment; run `depot mr threads --id %s --pending` before retrying", mr.Id)
	}
	if o.json {
		return o.writeJSON(cmd, resp.Msg)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Added comment %s to your pending review of %s; only you see it until you submit with `depot mr review --pending`\n", printable(c.Id), printable(mr.Id))
	return err
}

func newDiscardReview(o *options) *cobra.Command {
	var t target
	cmd := &cobra.Command{Use: "discard-review [branch]", Short: "Discard your pending review and its line comments", Args: cobra.MaximumNArgs(1),
		Long: "Discard the review you started on a merge request and have not submitted.\nIts line comments are deleted; nobody else has seen them. Submitted reviews are not touched.",
		Example: `  # Discard your pending review of the current branch's merge request
  depot mr discard-review

  # Without a checkout
  depot mr discard-review --id <merge-request-id>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := t.check(cmd, args)
			if err != nil {
				return err
			}
			if err := o.authenticateFor(cmd, name); err != nil {
				return err
			}
			id := t.id
			if name != "" {
				found, err := o.get(cmd, name)
				if err != nil {
					return err
				}
				id = found.MergeRequest.Id
			}
			pending, err := o.pendingReview(cmd.Context(), id)
			if err != nil {
				return reviewsUnavailable(err, "nothing was discarded")
			}
			if pending == nil {
				_, err = fmt.Fprintln(cmd.ErrOrStderr(), "No pending review")
				return err
			}
			response, err := api.NewMergeRequestReviewClient().DiscardPendingReview(cmd.Context(), request(o, &code.DiscardPendingReviewRequest{MergeRequestId: id, ReviewId: pending.Id}))
			if err != nil {
				return reviewsUnavailable(err, "nothing was discarded")
			}
			if o.json {
				return o.writeJSON(cmd, response.Msg)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Discarded your pending review of %s (%s deleted)\n", printable(id), lineComments(pending.LineCommentCount))
			return err
		},
	}
	t.register(cmd)
	return cmd
}
