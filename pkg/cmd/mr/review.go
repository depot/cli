package mr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

// noReviews reports whether the API does not serve reviews: the organization has them off, or the API predates them.
func noReviews(err error) bool { return api.Unserved(err) }

// reviewsUnavailable says so when err is noReviews; nothing names what the command did not do.
func reviewsUnavailable(err error, nothing string) error {
	if !noReviews(err) {
		return err
	}
	return fmt.Errorf("reviews are not enabled for this organization; %s: %w", nothing, err)
}

// validRequestKey reports whether key is 1 to 128 ASCII letters, digits, hyphens or underscores.
func validRequestKey(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for _, r := range key {
		letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !letter && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// uncertain reports whether a failed call may still have been applied, so the same submission is worth retrying.
func uncertain(err error) bool {
	if err == nil {
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled, connect.CodeInternal, connect.CodeUnknown:
		return true
	}
	return false
}

func verdictPast(v code.Review_Verdict) string {
	switch v {
	case code.Review_VERDICT_APPROVE:
		return "Approved"
	case code.Review_VERDICT_REQUEST_CHANGES:
		return "Requested changes on"
	}
	return "Commented on"
}

func newReview(o *options) *cobra.Command {
	var t target
	var body bodyFlags
	var approve, changes, comment, pending bool
	var head, base, key, pendingID, linesFile string
	cmd := &cobra.Command{Use: "review [branch]", Short: "Approve, request changes on, or comment on a merge request", Args: cobra.MaximumNArgs(1),
		Long: "Submit a review of an open merge request with a verdict and a written summary.\nChoose --approve, --request-changes or --comment. A summary is required unless you approve.\nThe review is recorded against the head commit; pass --expected-head-oid to review only the commit you read, and a newer head is refused.\nApproving or requesting changes replaces where you stood before; commenting does not. You cannot approve or request changes on your own merge request.\nWith --pending the review you started with `depot mr comment --pending` is submitted, line comments included; its summary is then optional.\n" + lineCommentsHelp + " A summary is then optional too.\nAfter an uncertain response, repeat the command with the --request-key (or --pending-review-id) and --expected-head-oid it names: the review is not stored twice.",
		Example: `  # Approve the merge request of the current branch
  depot mr review --approve

  # Request changes on a branch's merge request
  depot mr review feature --request-changes --body "Handle the empty list"

  # Submit your pending review and its line comments
  depot mr review --request-changes --pending

  # Request changes with comments on lines of the diff, in one call
  depot mr review --request-changes --body "Two things" --line-comments comments.json --expected-head-oid <headOid> --expected-base-oid <baseOid>

  # Comment on the exact commit you read, without a checkout
  depot mr review --id <merge-request-id> --comment --body-file notes.md --expected-head-oid <commit>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := t.check(cmd, args)
			if err != nil {
				return err
			}
			verdict := code.Review_VERDICT_COMMENT
			switch {
			case approve:
				verdict = code.Review_VERDICT_APPROVE
			case changes:
				verdict = code.Review_VERDICT_REQUEST_CHANGES
			}
			if linesFile == "-" && body.file == "-" {
				return fmt.Errorf("--line-comments and --body-file cannot both read standard input")
			}
			text, _, err := body.read(cmd)
			if err != nil {
				return err
			}
			pending = pending || cmd.Flags().Changed("pending-review-id")
			if cmd.Flags().Changed("pending-review-id") && strings.TrimSpace(pendingID) == "" {
				return fmt.Errorf("--pending-review-id must not be blank")
			}
			var lines []lineComment
			if cmd.Flags().Changed("line-comments") {
				if lines, err = readLineComments(cmd, linesFile); err != nil {
					return err
				}
			}
			if verdict != code.Review_VERDICT_APPROVE && strings.TrimSpace(text) == "" && !pending && len(lines) == 0 {
				return fmt.Errorf("--body or --body-file is required unless you approve or send --line-comments")
			}
			if cmd.Flags().Changed("expected-head-oid") && !mergeOID.MatchString(head) {
				return fmt.Errorf("--expected-head-oid must be a lowercase hexadecimal SHA-1 or SHA-256 object ID")
			}
			if cmd.Flags().Changed("expected-base-oid") && ((base != "" && !mergeOID.MatchString(base)) || len(lines) == 0) {
				return fmt.Errorf("--expected-base-oid goes with --line-comments and must be empty or a lowercase hexadecimal SHA-1 or SHA-256 object ID")
			}
			// Line numbers mean the diff the reviewer read: its two commits come from them, never from what is current now.
			if len(lines) > 0 && !(cmd.Flags().Changed("expected-head-oid") && cmd.Flags().Changed("expected-base-oid")) {
				return fmt.Errorf("--line-comments needs --expected-head-oid and --expected-base-oid: the headOid and stored baseOid `depot mr view --json` showed for the diff you read (pass an empty --expected-base-oid when it shows none)")
			}
			if cmd.Flags().Changed("request-key") && !validRequestKey(key) {
				return fmt.Errorf("--request-key must contain 1-128 ASCII letters, digits, hyphens or underscores")
			}
			if err := o.authenticateFor(cmd, name); err != nil {
				return err
			}
			var found *code.GetMergeRequestResponse
			if t.id != "" {
				found, err = o.getByID(cmd, t.id)
			} else {
				found, err = o.get(cmd, name)
			}
			if err != nil {
				return err
			}
			mr := found.MergeRequest
			if (t.id != "" && mr.Id != t.id) || (o.repo != "" && mr.RepositoryId != o.repo) {
				return fmt.Errorf("API returned a different merge request or repository")
			}
			// A repeated submission can recover a stored review after the merge request closes; the API refuses new ones.
			replay := cmd.Flags().Changed("request-key") || pendingID != ""
			if !replay || !cmd.Flags().Changed("expected-head-oid") {
				if err := requireState(mr, name, code.MergeRequest_STATE_OPEN); err != nil {
					return err
				}
			}
			if head == "" {
				head = mr.HeadOid
			}
			if !mergeOID.MatchString(head) {
				return fmt.Errorf("API returned no valid merge request head")
			}
			if key == "" {
				var random [16]byte
				if _, err := rand.Read(random[:]); err != nil {
					return err
				}
				key = hex.EncodeToString(random[:])
			}
			// The API finds a pending review by its ID, so a repeat after it was sent must name it: it is no longer listed as pending.
			if pending && pendingID == "" {
				mine, err := o.pendingReview(cmd.Context(), mr.Id)
				switch {
				case err != nil:
					return reviewsUnavailable(err, "nothing was submitted")
				case mine == nil:
					return fmt.Errorf("you have no pending review of %s; %s", mr.Id, pendingHelp)
				case mine.LineCommentCount == 0 && verdict != code.Review_VERDICT_APPROVE && strings.TrimSpace(text) == "":
					return fmt.Errorf("your pending review has no line comments; --body or --body-file is required unless you approve")
				}
				pendingID = mine.Id
			}
			retry := fmt.Sprintf("--request-key %s --expected-head-oid %s", key, head)
			if len(lines) > 0 {
				retry += fmt.Sprintf(" --expected-base-oid %q and the same --line-comments", base)
			}
			if pending {
				retry = fmt.Sprintf("--pending-review-id %s --request-key %s --expected-head-oid %s", pendingID, key, head)
			}
			submit := &code.SubmitReviewRequest{MergeRequestId: mr.Id, Verdict: verdict, Body: text, ExpectedHeadOid: head, RequestKey: key, PendingReviewId: pendingID, LineComments: reviewLineComments(lines, head, base)}
			response, err := api.NewMergeRequestReviewClient().SubmitReview(cmd.Context(), request(o, submit))
			switch {
			case noReviews(err):
				return reviewsUnavailable(err, "nothing was submitted")
			case connect.CodeOf(err) == connect.CodeAborted:
				return fmt.Errorf("the merge request head is no longer %s; nothing was submitted. Read the new commits and review again: %w", head, err)
			case uncertain(err):
				return fmt.Errorf("the review may not have been stored; repeat the command with %s and the same verdict and body: %w", retry, err)
			case err != nil:
				return err
			}
			review := response.Msg.Review
			if review == nil || review.Id == "" || review.MergeRequestId != mr.Id || review.HeadOid != head || review.Verdict != verdict || (pending && review.Id != pendingID) {
				return fmt.Errorf("API did not confirm the requested review; run `depot mr reviews --id %s` before repeating with %s", mr.Id, retry)
			}
			// An API from before line comments drops them unread and stores the review alone.
			if len(lines) > 0 && int(review.LineCommentCount) != len(lines) {
				return fmt.Errorf("review %s was stored with %s, not the %d sent: this API may not take line comments with a review. Check `depot mr threads --id %s` and add what is missing with `depot mr comment`", review.Id, lineComments(review.LineCommentCount), len(lines), mr.Id)
			}
			if o.json {
				return o.writeJSON(cmd, response.Msg)
			}
			with := ""
			if (pending || len(lines) > 0) && review.LineCommentCount > 0 {
				with = " with " + lineComments(review.LineCommentCount)
			}
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s at %s%s (review %s)\n", verdictPast(review.Verdict), printable(mr.Id), printable(review.HeadOid), with, printable(review.Id)); err != nil {
				return err
			}
			if pending {
				return nil
			}
			// A pending review is never sent unasked; say so, without letting a slow read hold up a stored review.
			ctx, cancel := context.WithTimeout(cmd.Context(), standingsTimeout)
			defer cancel()
			if mine, _ := o.pendingReview(ctx, mr.Id); mine != nil {
				_, err = fmt.Fprintf(cmd.ErrOrStderr(), "Your pending review (%s) was not submitted with it; submit it with `depot mr review --pending`, or discard it with `depot mr discard-review`\n", lineComments(mine.LineCommentCount))
			}
			return err
		},
	}
	t.register(cmd)
	body.register(cmd, "Review summary (required unless you approve)")
	cmd.Flags().BoolVar(&approve, "approve", false, "Approve the merge request")
	cmd.Flags().BoolVar(&changes, "request-changes", false, "Request changes to the merge request")
	cmd.Flags().BoolVar(&comment, "comment", false, "Comment without approving or requesting changes")
	cmd.MarkFlagsMutuallyExclusive("approve", "request-changes", "comment")
	cmd.MarkFlagsOneRequired("approve", "request-changes", "comment")
	cmd.Flags().BoolVar(&pending, "pending", false, "Submit your pending review, with its line comments")
	cmd.Flags().StringVar(&pendingID, "pending-review-id", "", "Repeat the submission of this pending review after an uncertain response")
	cmd.Flags().StringVar(&linesFile, "line-comments", "", `JSON file of comments on lines of the diff, written with the review ("-" reads standard input)`)
	cmd.MarkFlagsMutuallyExclusive("line-comments", "pending")
	cmd.MarkFlagsMutuallyExclusive("line-comments", "pending-review-id")
	cmd.Flags().StringVar(&base, "expected-base-oid", "", "With --line-comments, the stored baseOid of the diff you read, from mr view --json (empty when it shows none); a moved base is refused")
	cmd.Flags().StringVar(&head, "expected-head-oid", "", "Review only this source commit; a moved head is refused")
	cmd.Flags().StringVar(&key, "request-key", "", "Retry key (generated when omitted; reuse it after an uncertain response)")
	return cmd
}

func reviewState(r *code.Review) string {
	verdict := label(r.Verdict, "VERDICT_")
	if r.State == code.Review_STATE_SUBMITTED || r.State == code.Review_STATE_UNSPECIFIED {
		return verdict
	}
	return verdict + " (" + label(r.State, "STATE_") + ")"
}

// writeReviews prints one block per review, oldest first as the API returns them.
func writeReviews(cmd *cobra.Command, reviews []*code.Review) error {
	var b strings.Builder
	for _, r := range reviews {
		when := ""
		if r.SubmittedAt != nil {
			when = "  " + r.SubmittedAt.AsTime().UTC().Format("2006-01-02 15:04 UTC")
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s%s\n", printable(r.Id), reviewState(r), reviewerName(r.Reviewer), printable(r.HeadOid), when)
		if d := r.Dismissal; d != nil {
			fmt.Fprintf(&b, "    dismissed by %s: %s\n", reviewerName(d.DismissedBy), printable(d.Reason))
		}
		for _, line := range strings.Split(strings.TrimRight(printableText(r.Body), "\n"), "\n") {
			if line != "" {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), b.String())
	return err
}

func newReviews(o *options) *cobra.Command {
	var t target
	var limit int32
	var page string
	cmd := &cobra.Command{Use: "reviews [branch]", Short: "List the reviews of a merge request", Args: cobra.MaximumNArgs(1),
		Long: "List every review of a merge request, oldest first: its ID, verdict, reviewer, the commit it was submitted on and its summary.\nA review that was dismissed or withdrawn stays in the list, marked.\nAfter the last review comes where each reviewer stands now: their latest approval or request for changes, unless it was dismissed or withdrawn.",
		Example: `  # List the reviews of the current branch's merge request
  depot mr reviews

  # List the reviews of a merge request by ID, as JSON
  depot mr reviews --id <merge-request-id> --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := t.check(cmd, args)
			if err != nil {
				return err
			}
			if limit < 1 || limit > 100 {
				return fmt.Errorf("--limit must be between 1 and 100")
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
			response, err := api.NewMergeRequestReviewClient().ListReviews(cmd.Context(), request(o, &code.ListReviewsRequest{MergeRequestId: id, PageSize: limit, PageToken: page}))
			if err != nil {
				return reviewsUnavailable(err, "there are no reviews to list")
			}
			for _, r := range response.Msg.Reviews {
				if r == nil || r.MergeRequestId != id {
					return fmt.Errorf("API returned a review for another merge request")
				}
			}
			if o.json {
				return o.writeJSON(cmd, response.Msg)
			}
			if len(response.Msg.Reviews) == 0 && page == "" {
				if _, err = fmt.Fprintln(cmd.ErrOrStderr(), "No reviews"); err != nil {
					return err
				}
				_, err = fmt.Fprint(cmd.OutOrStdout(), pendingText(response.Msg.PendingReview))
				return err
			}
			if err := writeReviews(cmd, response.Msg.Reviews); err != nil {
				return err
			}
			if response.Msg.NextPageToken == "" {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), standingText(response.Msg, "")+pendingText(response.Msg.PendingReview)); err != nil {
					return err
				}
			}
			if response.Msg.NextPageToken != "" {
				_, err = fmt.Fprintf(cmd.ErrOrStderr(), "More reviews: rerun with --page-token %s\n", printable(response.Msg.NextPageToken))
			}
			return err
		},
	}
	t.register(cmd)
	cmd.Flags().Int32Var(&limit, "limit", 50, "Reviews per page (1-100)")
	cmd.Flags().StringVar(&page, "page-token", "", "Continue a previous listing from its next page token")
	return cmd
}

// standingsTimeout bounds the optional read of reviews, so a stalled one cannot hold up `depot mr view`.
var standingsTimeout = 10 * time.Second

// standings reads where each reviewer stands, for `depot mr view`.
// An API without reviews has none; any other failure is a note on stderr, not a failed view.
func (o *options) standings(cmd *cobra.Command, id string) *code.ListReviewsResponse {
	ctx, cancel := context.WithTimeout(cmd.Context(), standingsTimeout)
	defer cancel()
	response, err := api.NewMergeRequestReviewClient().ListReviews(ctx, request(o, &code.ListReviewsRequest{MergeRequestId: id, PageSize: 1}))
	if noReviews(err) {
		return nil
	}
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Reviews could not be read: %v\n", err)
		return nil
	}
	return response.Msg
}

func reviewerName(a *code.MergeRequestActor) string {
	if name := strings.TrimSpace(printable(a.GetDisplayName())); name != "" {
		return fmt.Sprintf("%s (%s)", name, actorName(a))
	}
	return actorName(a)
}

// standingText lists each reviewer's standing; head, when known, marks a review of an older commit.
// It is empty when the API sent no reviews, so the view of a merge request nobody reviewed is unchanged.
func standingText(reviews *code.ListReviewsResponse, head string) string {
	if reviews == nil || len(reviews.Standings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Reviews:")
	if reviews.ChangesRequested {
		b.WriteString(" changes requested")
	}
	b.WriteByte('\n')
	for _, s := range reviews.Standings {
		fmt.Fprintf(&b, "  %s: %s", label(s.State, "STATE_"), reviewerName(s.Reviewer))
		if head != "" && s.HeadOid != "" && s.HeadOid != head {
			fmt.Fprintf(&b, " (on an earlier commit, %s)", printable(s.HeadOid))
		}
		b.WriteByte('\n')
	}
	return b.String()
}
