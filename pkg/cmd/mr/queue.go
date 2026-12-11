package mr

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

func newQueue(o *options) *cobra.Command {
	var base string
	list := &cobra.Command{Use: "list", Short: "List a branch's merge queue in merge order", Args: cobra.NoArgs,
		Long: "List the merge requests queued to merge into a branch, in merge order: place in line, merge request, state, source branch, Depot CI run, who queued it (a member's ID, or the kind and ID of a CI job, token or app), and the merge requests ahead that it is tested with.\nA state marked stale is merged and tested again, because the queue ahead of it changed.\nA branch has a merge queue when an active ruleset's merge queue rule covers it; without one, the command says so.\nWithout --branch, lists the queue of the repository default branch. --json also includes recently finished entries. In --json, entries are in merge order, so a merge request's place in line is its index in entries plus one; position is an ordering number that can have gaps (5 and 6 for a queue of two), not the place in line.",
		Example: `  # List the merge queue of the default branch
  depot mr queue list

  # List another branch's queue, without a checkout
  depot mr queue list --branch <branch> --repo <repository-id>

  # Include recently finished entries and why they left the queue
  depot mr queue list --json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			branch := base
			if branch == "" {
				var err error
				if branch, err = o.defaultBranch(cmd); err != nil {
					return err
				}
			}
			resp, err := api.NewMergeQueueClient().ListMergeQueueEntries(cmd.Context(), request(o, &code.ListMergeQueueEntriesRequest{RepositoryId: o.repo, BaseBranch: branch}))
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, resp.Msg)
			}
			// Unset by an API older than the field. Entries queued before the rule went away still merge, so they are listed.
			if resp.Msg.Attached != nil && !resp.Msg.GetAttached() {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%[1]s has no merge queue. Add the merge queue rule to an active ruleset that covers %[1]s.\n", printable(branch))
			} else if len(resp.Msg.Entries) == 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The %s merge queue is empty\n", printable(branch))
			}
			// On stderr, so the rows on stdout stay one per queued merge request.
			for _, e := range resp.Msg.RecentEntries {
				if e.State == code.MergeQueueEntry_STATE_FAILED {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Removed %s (%s): %s\n", e.MergeRequestId, printable(e.SourceBranch), printable(cmp.Or(e.FailureMessage, e.FailureReason, "failed")))
				}
			}
			queued := map[string]string{}
			for _, e := range resp.Msg.Entries {
				queued[e.EntryId] = e.MergeRequestId
			}
			for i, e := range resp.Msg.Entries {
				state := label(e.State, "STATE_")
				if e.Stale {
					state += " (stale)"
				}
				with := make([]string, 0, len(e.TestedWithEntryIds))
				for _, id := range e.TestedWithEntryIds {
					if mr := queued[id]; mr != "" {
						id = mr
					}
					with = append(with, printable(id))
				}
				// The place in line is the row's index: the API's position is a sequence number with gaps.
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", i+1, e.MergeRequestId, state, printable(e.SourceBranch), dash(e.CiRunId), queuedBy(e), dash(strings.Join(with, ","))); err != nil {
					return err
				}
			}
			return nil
		},
	}
	list.Flags().StringVar(&base, "branch", "", "Base branch whose queue to list (defaults to the repository default branch)")
	cmd := &cobra.Command{Use: "queue", Short: "Show merge queues", RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.AddCommand(list)
	return cmd
}

// queuedBy is the member's ID, as the column always was, or the kind and ID of anything else that queued the entry.
func queuedBy(e *code.MergeQueueEntry) string {
	if by := e.EnqueuedBy; by != nil && by.Kind != code.MergeRequestActor_KIND_USER {
		return actorName(by)
	}
	return dash(e.EnqueuedByUserId)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// defaultBranch asks the API for the default branch of o.repo. It needs no organization: with none selected the API
// answers for the token's own, as it does for an organization token, a CI job token or an agent turn.
func (o *options) defaultBranch(cmd *cobra.Command) (string, error) {
	res, err := api.NewCodeClient().GetRepository(cmd.Context(), request(o, &code.GetRepositoryRequest{Lookup: &code.GetRepositoryRequest_RepositoryId{RepositoryId: o.repo}}))
	if err != nil {
		return "", fmt.Errorf("repository lookup failed (%s); check --org and repository access, or pass --branch", connect.CodeOf(err))
	}
	repo := res.Msg.GetRepository()
	if repo.GetRepositoryId() != o.repo || repo.GetDefaultBranch() == "" {
		return "", fmt.Errorf("repository lookup returned no default branch; pass --branch")
	}
	return repo.DefaultBranch, nil
}

// queueChange is what `depot mr merge` does to a merge queue: add the merge request or, with dequeue, remove it or,
// with jump, move its entry to the front.
type queueChange struct {
	id, name      string
	dequeue, jump bool
	// head is the commit the caller reviewed, the only one the API is asked to queue; baseRef is the destination they
	// expect, checked before queueing.
	head, baseRef string
}

func (o *options) queueMerge(cmd *cobra.Command, q queueChange) error {
	if err := o.authenticateFor(cmd, q.name); err != nil {
		return err
	}
	var found *code.GetMergeRequestResponse
	var err error
	if q.name != "" {
		found, err = o.get(cmd, q.name)
	} else {
		found, err = o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: &code.GetMergeRequestRequest_MergeRequestId{MergeRequestId: q.id}})
	}
	if err != nil {
		return err
	}
	mr := found.MergeRequest
	if o.repo != "" && mr.RepositoryId != o.repo {
		return fmt.Errorf("merge request %s does not belong to repository %s", mr.Id, o.repo)
	}
	client := api.NewMergeQueueClient()
	if q.jump {
		atFront := !o.json && o.atFront(cmd.Context(), mr)
		resp, err := client.JumpMergeQueueEntry(cmd.Context(), request(o, &code.JumpMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id}))
		if err != nil {
			return err
		}
		if o.json {
			return o.writeJSON(cmd, resp.Msg)
		}
		entry := resp.Msg.GetEntry()
		line := "Moved %s to the front of the %s merge queue\n"
		if atFront {
			line = "%s is already at the front of the %s merge queue\n"
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), line, mr.Id, printable(entry.GetBaseBranch()))
		return err
	}
	if !q.dequeue {
		if mr.HeadOid != q.head {
			return fmt.Errorf("merge request %s is at %s, not the %s you reviewed; nothing was queued. Update your local branch and review it before retrying", mr.Id, printable(mr.HeadOid), q.head)
		}
		if q.baseRef != "" && mr.BaseRef != q.baseRef {
			return fmt.Errorf("merge request %s merges into %q, not %q; nothing was queued", mr.Id, printable(mr.BaseRef), q.baseRef)
		}
		// The API queues only this head onto this destination, and records a request to queue it later only for both.
		resp, err := client.EnqueueMergeQueueEntry(cmd.Context(), request(o, &code.EnqueueMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, WhenReady: true, ExpectedHeadOid: &q.head, ExpectedBaseRef: &mr.BaseRef}))
		if connect.CodeOf(err) == connect.CodeAborted {
			// Aborted is either or both: a second read says which, so a changed destination is never passed off as a push.
			now, readErr := o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: &code.GetMergeRequestRequest_MergeRequestId{MergeRequestId: mr.Id}})
			switch {
			case readErr != nil:
				return fmt.Errorf("merge request %s changed after it was read: its head moved or its destination changed; nothing was queued. Run `depot mr view --id %s` and review it before retrying: %w", mr.Id, mr.Id, err)
			case now.MergeRequest.BaseRef == mr.BaseRef:
				return fmt.Errorf("merge request %s moved past the %s you reviewed; nothing was queued. Update your local branch and review it before retrying: %w", mr.Id, q.head, err)
			case now.MergeRequest.HeadOid == q.head:
				return fmt.Errorf("merge request %s now merges into %q, not %q; nothing was queued. Review it against the new destination before retrying: %w", mr.Id, printable(now.MergeRequest.BaseRef), mr.BaseRef, err)
			}
			return fmt.Errorf("merge request %s moved past the %s you reviewed and now merges into %q, not %q; nothing was queued. Update your local branch and review it against the new destination before retrying: %w", mr.Id, q.head, printable(now.MergeRequest.BaseRef), mr.BaseRef, err)
		}
		if err != nil {
			return asRuleRefusal(err)
		}
		if o.json {
			return o.writeJSON(cmd, resp.Msg)
		}
		if resp.Msg.Entry == nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s will be queued to merge into %s once its rules are met\n", mr.Id, printable(mr.BaseRef))
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Queued %s to merge into %s\n", mr.Id, printable(resp.Msg.GetEntry().GetBaseBranch()))
		return err
	}
	entry, _, err := o.queueEntry(cmd.Context(), mr)
	if err != nil {
		return err
	}
	req := &code.CancelMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, EntryId: entry.GetEntryId()}
	if entry == nil {
		req.MergeRequestId = mr.Id
	}
	resp, err := client.CancelMergeQueueEntry(cmd.Context(), request(o, req))
	if err != nil {
		return err
	}
	if o.json {
		return o.writeJSON(cmd, resp.Msg)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from the %s merge queue\n", mr.Id, printable(mr.BaseRef))
	return err
}

// atFront reports whether a jump has nothing to move: only entries that are already merging are ahead of the merge
// request in its queue. The read is bounded, and a failed one reports false.
func (o *options) atFront(ctx context.Context, mr *code.MergeRequest) bool {
	ctx, cancel := context.WithTimeout(ctx, standingsTimeout)
	defer cancel()
	resp, err := api.NewMergeQueueClient().ListMergeQueueEntries(ctx, request(o, &code.ListMergeQueueEntriesRequest{RepositoryId: mr.RepositoryId, BaseBranch: mr.BaseRef}))
	if err != nil {
		return false
	}
	for _, e := range resp.Msg.Entries {
		if e.MergeRequestId == mr.Id {
			return true
		}
		if e.State != code.MergeQueueEntry_STATE_LANDING {
			return false
		}
	}
	return false
}

// queueLine is the merge queue line of `depot mr view`, empty when the merge request is not queued.
// The read is optional and bounded like standings: an API without merge queues has none, and any other failure is a
// note on stderr, not a failed view.
func (o *options) queueLine(cmd *cobra.Command, mr *code.MergeRequest) string {
	ctx, cancel := context.WithTimeout(cmd.Context(), standingsTimeout)
	defer cancel()
	entry, place, err := o.queueEntry(ctx, mr)
	if err != nil && !api.Unserved(err) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Merge queue could not be read: %v\n", err)
	}
	if entry == nil && mr.QueueWhenReady != nil {
		return "Queue: will be queued once its rules are met\n"
	}
	if entry == nil {
		return ""
	}
	return fmt.Sprintf("Queue: %s, position %d\n", label(entry.State, "STATE_"), place)
}

// queueEntry returns the merge request's unfinished entry in its base branch's queue and its 1-based place in line,
// or nil.
func (o *options) queueEntry(ctx context.Context, mr *code.MergeRequest) (*code.MergeQueueEntry, int, error) {
	resp, err := api.NewMergeQueueClient().ListMergeQueueEntries(ctx, request(o, &code.ListMergeQueueEntriesRequest{RepositoryId: mr.RepositoryId, BaseBranch: mr.BaseRef}))
	if err != nil {
		return nil, 0, err
	}
	for i, e := range resp.Msg.Entries {
		if e.MergeRequestId == mr.Id {
			return e, i + 1, nil
		}
	}
	return nil, 0, nil
}
