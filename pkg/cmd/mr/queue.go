package mr

import (
	"fmt"

	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/coderepo"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

func newQueue(o *options) *cobra.Command {
	var base string
	list := &cobra.Command{Use: "list", Short: "List a branch's merge queue in landing order", Args: cobra.NoArgs,
		Long: "List the merge requests queued to land on a branch, in landing order: position, merge request, state, source branch, Depot CI run and the user who queued it.\nWithout --branch, lists the queue of the repository default branch. --json also includes recently finished entries.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			if base == "" {
				repo, err := coderepo.Lookup(cmd.Context(), o.org, o.token, o.repo, "")
				if err != nil {
					return err
				}
				base = repo.DefaultBranch
			}
			resp, err := api.NewMergeQueueClient().ListMergeQueueEntries(cmd.Context(), request(o, &code.ListMergeQueueEntriesRequest{RepositoryId: o.repo, BaseBranch: base}))
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, resp.Msg)
			}
			if len(resp.Msg.Entries) == 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "The %s merge queue is empty\n", printable(base))
			}
			for i, e := range resp.Msg.Entries {
				run := e.CiRunId
				if run == "" {
					run = "-"
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\t%s\t%s\t%s\n", i+1, e.MergeRequestId, label(e.State, "STATE_"), printable(e.SourceBranch), run, e.EnqueuedByUserId); err != nil {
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

// queueMerge adds the merge request to its base branch's merge queue or, with dequeue, removes it or, with jump, moves
// its entry to the front.
func (o *options) queueMerge(cmd *cobra.Command, id, name string, dequeue, jump bool) error {
	if err := o.authenticateFor(cmd, name); err != nil {
		return err
	}
	var found *code.GetMergeRequestResponse
	var err error
	if name != "" {
		found, err = o.get(cmd, name)
	} else {
		found, err = o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: &code.GetMergeRequestRequest_MergeRequestId{MergeRequestId: id}})
	}
	if err != nil {
		return err
	}
	mr := found.MergeRequest
	if o.repo != "" && mr.RepositoryId != o.repo {
		return fmt.Errorf("merge request %s does not belong to repository %s", mr.Id, o.repo)
	}
	client := api.NewMergeQueueClient()
	if jump {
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
	if !dequeue {
		resp, err := client.EnqueueMergeQueueEntry(cmd.Context(), request(o, &code.EnqueueMergeQueueEntryRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, WhenReady: true}))
		if err != nil {
			return asRuleRefusal(err)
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
	entry, _, err := o.queueEntry(cmd, mr)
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

// queueEntry returns the merge request's unfinished entry in its base branch's queue and its 1-based position, or nil.
func (o *options) queueEntry(cmd *cobra.Command, mr *code.MergeRequest) (*code.MergeQueueEntry, int, error) {
	resp, err := api.NewMergeQueueClient().ListMergeQueueEntries(cmd.Context(), request(o, &code.ListMergeQueueEntriesRequest{RepositoryId: mr.RepositoryId, BaseBranch: mr.BaseRef}))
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
