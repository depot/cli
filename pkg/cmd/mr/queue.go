package mr

import (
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
	list := &cobra.Command{Use: "list", Short: "List a branch's merge queue in landing order", Args: cobra.NoArgs,
		Long: "List the merge requests queued to land on a branch, in landing order: place in line, merge request, state, source branch, Depot CI run, the user who queued it, and the merge requests ahead that it is tested with.\nA state marked stale is merged and tested again, because the queue ahead of it changed.\nWithout --branch, lists the queue of the repository default branch. --json also includes recently finished entries.",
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
			if len(resp.Msg.Entries) == 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The %s merge queue is empty\n", printable(branch))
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
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", i+1, e.MergeRequestId, state, printable(e.SourceBranch), dash(e.CiRunId), e.EnqueuedByUserId, dash(strings.Join(with, ","))); err != nil {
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
	// head is the commit the caller reviewed and baseRef the destination they expect, checked before queueing.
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
		resp, err := client.JumpMergeQueueEntry(cmd.Context(), request(o, &code.JumpMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id}))
		if err != nil {
			return err
		}
		if o.json {
			return o.writeJSON(cmd, resp.Msg)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Moved %s to the front of the %s merge queue\n", mr.Id, printable(resp.Msg.GetEntry().GetBaseBranch()))
		return err
	}
	if !q.dequeue {
		if mr.HeadOid != q.head {
			return fmt.Errorf("merge request %s is at %s, not the %s you reviewed; nothing was queued. Update your local branch and review it before retrying", mr.Id, printable(mr.HeadOid), q.head)
		}
		if q.baseRef != "" && mr.BaseRef != q.baseRef {
			return fmt.Errorf("merge request %s lands on %q, not %q; nothing was queued", mr.Id, printable(mr.BaseRef), q.baseRef)
		}
		resp, err := client.EnqueueMergeQueueEntry(cmd.Context(), request(o, &code.EnqueueMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, WhenReady: true}))
		if err != nil {
			return asRuleRefusal(err)
		}
		if resp.Msg.Entry, err = o.confirmQueued(cmd, mr, resp.Msg.Entry, q.head, mr.BaseRef); err != nil {
			return err
		}
		if o.json {
			return o.writeJSON(cmd, resp.Msg)
		}
		if resp.Msg.Entry == nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s will be queued to land on %s once its rules are met\n", mr.Id, printable(mr.BaseRef))
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Queued %s to land on %s\n", mr.Id, printable(resp.Msg.GetEntry().GetBaseBranch()))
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

// confirmQueued takes the merge request back out of the queue when what was queued is not the head the caller
// reviewed, or lands on another branch than base: the API queues what it sees, and a push or a retarget can land
// between the lookup and the enqueue.
// With no entry the API recorded a request to queue the merge request once its rules are met, which a later push
// clears (QueueWhenReady). By now that request may already have become an entry, so both are looked for, and the
// entry found is returned.
func (o *options) confirmQueued(cmd *cobra.Command, mr *code.MergeRequest, entry *code.MergeQueueEntry, head, base string) (*code.MergeQueueEntry, error) {
	undo := &code.CancelMergeQueueEntryRequest{RepositoryId: mr.RepositoryId}
	queued, onto := "", ""
	if entry == nil {
		now, err := o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: &code.GetMergeRequestRequest_MergeRequestId{MergeRequestId: mr.Id}})
		switch {
		case err != nil:
			undo.MergeRequestId = mr.Id
		case now.MergeRequest.QueueWhenReady != nil:
			undo.MergeRequestId, queued, onto = mr.Id, now.MergeRequest.HeadOid, now.MergeRequest.BaseRef
		default:
			// The entry is in the queue of the branch the merge request had then, which a retarget since has changed.
			for i, onto := range []string{base, now.MergeRequest.BaseRef} {
				if entry != nil || (i > 0 && onto == base) {
					break
				}
				if entry, _, err = o.queueEntry(cmd.Context(), &code.MergeRequest{Id: mr.Id, RepositoryId: mr.RepositoryId, BaseRef: onto}); err != nil {
					return nil, fmt.Errorf("merge request %s could not be confirmed queued at the %s you reviewed: %w; check `depot mr view --id %s` before retrying", mr.Id, head, err, mr.Id)
				}
			}
			if entry == nil {
				return nil, fmt.Errorf("the request to queue merge request %s was cleared while it was being recorded, as a push to its branch does; nothing is queued. Review its head before retrying", mr.Id)
			}
		}
	}
	if entry != nil {
		undo.EntryId, queued, onto = entry.EntryId, hexOID(entry.SourceOid), entry.BaseBranch
	}
	if queued == head && onto == base {
		return entry, nil
	}
	if _, err := api.NewMergeQueueClient().CancelMergeQueueEntry(cmd.Context(), request(o, undo)); err != nil {
		return nil, fmt.Errorf("merge request %s could not be confirmed queued at the %s you reviewed to land on %q, and taking it back out failed (%s); run `depot mr merge --id %s --dequeue`, then review it before retrying", mr.Id, head, base, connect.CodeOf(err), mr.Id)
	}
	if queued == head {
		return nil, fmt.Errorf("merge request %s was retargeted from %q while it was being queued, so it was taken back out; review it before retrying", mr.Id, base)
	}
	return nil, fmt.Errorf("merge request %s moved past the %s you reviewed while it was being queued, so it was taken back out; update your local branch and review it before retrying", mr.Id, head)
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
