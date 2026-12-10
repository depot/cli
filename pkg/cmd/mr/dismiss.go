package mr

import (
	"fmt"
	"strings"

	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

func newDismissReview(o *options) *cobra.Command {
	var mrID, head, reason string
	cmd := &cobra.Command{Use: "dismiss-review <review-id> [branch]", Short: "Dismiss someone else's review, with a reason", Args: cobra.RangeArgs(1, 2),
		Long: "Dismiss a review of a merge request with a written reason.\nThe review stays in `depot mr reviews`, marked dismissed with who dismissed it and why, and no longer counts toward where its reviewer stands.\nOrganization owners can dismiss any review; other members can dismiss reviews on merge requests they did not open.\nThe merge request is the current branch's unless a branch or --id names another; --head also names the branch. `depot mr reviews` prints the review IDs.",
		Example: `  # Dismiss a review on the current branch's merge request
  depot mr dismiss-review <review-id> --reason "Addressed in the latest push"

  # Dismiss a review on another branch's merge request
  depot mr dismiss-review <review-id> <branch> --reason "Superseded"

  # Dismiss a review without a checkout
  depot mr dismiss-review <review-id> --id <merge-request-id> --reason "Reviewer is away"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			reviewID := strings.TrimSpace(args[0])
			if reviewID == "" {
				return fmt.Errorf("review ID must not be blank")
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason is required and must not be blank")
			}
			t := target{id: mrID}
			branchArgs := args[1:]
			if cmd.Flags().Changed("head") {
				if len(branchArgs) > 0 {
					return fmt.Errorf("pass a branch or --head, not both")
				}
				branchArgs = []string{head}
			}
			name, err := t.check(cmd, branchArgs)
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
			response, err := api.NewMergeRequestReviewClient().DismissReview(cmd.Context(), request(o, &code.DismissReviewRequest{MergeRequestId: id, ReviewId: reviewID, Reason: reason}))
			if err != nil {
				return reviewsUnavailable(err, "nothing was dismissed")
			}
			review := response.Msg.Review
			if review == nil || review.Id != reviewID || review.MergeRequestId != id || review.State != code.Review_STATE_DISMISSED {
				return fmt.Errorf("API did not confirm the dismissal; run `depot mr reviews --id %s` before retrying", id)
			}
			if o.json {
				return o.writeJSON(cmd, response.Msg)
			}
			if d := review.Dismissal; d != nil && strings.TrimSpace(d.Reason) != strings.TrimSpace(reason) {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Review %s was already dismissed by %s: %s\nYour reason was not recorded\n", printable(review.Id), reviewerName(d.DismissedBy), printable(d.Reason))
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Dismissed review %s (%s by %s)\n", printable(review.Id), label(review.Verdict, "VERDICT_"), reviewerName(review.Reviewer))
			return err
		},
	}
	cmd.Flags().StringVar(&mrID, "id", "", "Merge request ID, instead of a branch")
	cmd.Flags().StringVar(&head, "head", "", "Source branch of the merge request; the same as the branch argument")
	cmd.MarkFlagsMutuallyExclusive("id", "head")
	cmd.Flags().StringVar(&reason, "reason", "", "Why the review is dismissed (required)")
	return cmd
}
