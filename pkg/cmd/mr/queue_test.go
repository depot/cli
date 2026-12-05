package mr

import (
	"net/http"
	"strings"
	"testing"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func TestMergeQueueEnqueueDequeueListAndView(t *testing.T) {
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: fixture("abc")}, nil
	})
	mux.Handle(codev1beta2connect.MergeRequestReviewServiceListReviewsProcedure, http.NotFoundHandler())
	rpc(t, mux, codev1beta2connect.MergeQueueServiceEnqueueMergeQueueEntryProcedure, func(req *code.EnqueueMergeQueueEntryRequest) (*code.EnqueueMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || req.MergeRequestId != "mr_1" || !req.WhenReady {
			t.Errorf("wrong enqueue: %v", req)
		}
		return &code.EnqueueMergeQueueEntryResponse{Entry: &code.MergeQueueEntry{EntryId: "mqe_2", BaseBranch: "main"}}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceListMergeQueueEntriesProcedure, func(req *code.ListMergeQueueEntriesRequest) (*code.ListMergeQueueEntriesResponse, error) {
		if req.RepositoryId != "repo" || req.BaseBranch != "main" {
			t.Errorf("wrong list: %v", req)
		}
		return &code.ListMergeQueueEntriesResponse{Entries: []*code.MergeQueueEntry{
			{EntryId: "mqe_1", MergeRequestId: "mr_0", State: code.MergeQueueEntry_STATE_PASSED, SourceBranch: "other", CiRunId: "run_1", EnqueuedByUserId: "u_1"},
			{EntryId: "mqe_2", MergeRequestId: "mr_1", State: code.MergeQueueEntry_STATE_QUEUED, SourceBranch: "feature", EnqueuedByUserId: "u_2", BaseBranch: "main"},
		}}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceCancelMergeQueueEntryProcedure, func(req *code.CancelMergeQueueEntryRequest) (*code.CancelMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || req.EntryId != "mqe_2" || req.MergeRequestId != "" {
			t.Errorf("wrong cancel: %v", req)
		}
		return &code.CancelMergeQueueEntryResponse{}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceJumpMergeQueueEntryProcedure, func(req *code.JumpMergeQueueEntryRequest) (*code.JumpMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || req.MergeRequestId != "mr_1" {
			t.Errorf("wrong jump: %v", req)
		}
		return &code.JumpMergeQueueEntryResponse{Entry: &code.MergeQueueEntry{BaseBranch: "main"}}, nil
	})
	for args, want := range map[string]string{
		"merge --id mr_1 --jump":           "Moved mr_1 to the front of the main merge queue\n",
		"merge --id mr_1 --queue":          "Queued mr_1 to land on main\n",
		"merge --id mr_1 --dequeue":        "Removed mr_1 from the main merge queue\n",
		"queue list --branch main":         "1\tmr_0\tpassed\tother\trun_1\tu_1\n2\tmr_1\tqueued\tfeature\t-\tu_2\n",
		"view --id mr_1":                   "Queue: queued, position 2\n",
		"merge --id mr_1 --queue --squash": "",
	} {
		out, err := execute(t, strings.Fields(args)...)
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "--squash does not apply") {
				t.Errorf("%s: %q %v", args, out, err)
			}
		} else if err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %q %v", args, out, err)
		}
	}
}
