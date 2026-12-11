package mr

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
)

func oid(t *testing.T, head string) *gitv1.ObjectId {
	t.Helper()
	b, err := hex.DecodeString(head)
	if err != nil {
		t.Fatal(err)
	}
	return &gitv1.ObjectId{Value: &gitv1.ObjectId_Sha1{Sha1: b}}
}

// queueServer serves the merge queue of mr_1. queued is the commit an enqueue reports, "" for a request to queue the
// merge request once its rules are met; onto is the branch its entry lands on, and list the queue. head is the
// commit the API holds and base its destination: an enqueue expecting another is aborted. The calls are recorded by
// name.
type queueServer struct {
	queued, onto string
	head, base   string
	list         *code.ListMergeQueueEntriesResponse
	calls        []string
}

func serveQueue(t *testing.T, mux *http.ServeMux, s *queueServer) {
	t.Helper()
	rpc(t, mux, codev1beta2connect.MergeQueueServiceEnqueueMergeQueueEntryProcedure, func(req *code.EnqueueMergeQueueEntryRequest) (*code.EnqueueMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || req.MergeRequestId != "mr_1" || !req.WhenReady || req.ExpectedBaseRef == nil {
			t.Errorf("wrong enqueue: %v", req)
		}
		s.calls = append(s.calls, "enqueue "+req.GetExpectedHeadOid())
		if s.head != "" && req.GetExpectedHeadOid() != s.head {
			return nil, connect.NewError(connect.CodeAborted, errors.New("Head branch moved; refresh before queueing"))
		}
		if s.base != "" && req.GetExpectedBaseRef() != s.base {
			return nil, connect.NewError(connect.CodeAborted, errors.New("Base branch changed; refresh before queueing"))
		}
		if s.queued == "" {
			return &code.EnqueueMergeQueueEntryResponse{}, nil
		}
		return &code.EnqueueMergeQueueEntryResponse{Entry: &code.MergeQueueEntry{EntryId: "mqe_2", BaseBranch: s.onto, SourceOid: oid(t, s.queued)}}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceCancelMergeQueueEntryProcedure, func(req *code.CancelMergeQueueEntryRequest) (*code.CancelMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || (req.EntryId == "") == (req.MergeRequestId == "") {
			t.Errorf("wrong cancel: %v", req)
		}
		s.calls = append(s.calls, "cancel "+req.EntryId+req.MergeRequestId)
		return &code.CancelMergeQueueEntryResponse{}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceJumpMergeQueueEntryProcedure, func(req *code.JumpMergeQueueEntryRequest) (*code.JumpMergeQueueEntryResponse, error) {
		if req.RepositoryId != "repo" || req.MergeRequestId != "mr_1" {
			t.Errorf("wrong jump: %v", req)
		}
		return &code.JumpMergeQueueEntryResponse{Entry: &code.MergeQueueEntry{BaseBranch: "main"}}, nil
	})
	rpc(t, mux, codev1beta2connect.MergeQueueServiceListMergeQueueEntriesProcedure, func(req *code.ListMergeQueueEntriesRequest) (*code.ListMergeQueueEntriesResponse, error) {
		if req.RepositoryId != "repo" || (req.BaseBranch != "main" && req.BaseBranch != "release") {
			t.Errorf("wrong list: %v", req)
		}
		s.calls = append(s.calls, "list "+req.BaseBranch)
		if s.list == nil || req.BaseBranch != s.list.Entries[len(s.list.Entries)-1].BaseBranch {
			return &code.ListMergeQueueEntriesResponse{}, nil
		}
		return s.list, nil
	})
}

func queueEntries() *code.ListMergeQueueEntriesResponse {
	return &code.ListMergeQueueEntriesResponse{Entries: []*code.MergeQueueEntry{
		{EntryId: "mqe_1", MergeRequestId: "mr_0", State: code.MergeQueueEntry_STATE_PASSED, SourceBranch: "other", CiRunId: "run_1", EnqueuedByUserId: "u_1", Position: 40},
		{EntryId: "mqe_2", MergeRequestId: "mr_1", State: code.MergeQueueEntry_STATE_TESTING, SourceBranch: "feature", BaseBranch: "main", Position: 70,
			EnqueuedBy:         &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_CI_JOB, Id: ".depot/workflows/ci.yml"},
			TestedWithEntryIds: []string{"mqe_1"}, Stale: true},
	}, RecentEntries: []*code.MergeQueueEntry{{EntryId: "mqe_0", State: code.MergeQueueEntry_STATE_FAILED,
		FailedChecks: []*code.MergeQueueEntry_FailedCheck{{Name: "CI / Test", Reason: code.MergeQueueEntry_FailedCheck_REASON_TIMED_OUT}}}}}
}

func TestMergeQueueEnqueueDequeueListAndView(t *testing.T) {
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	head := strings.Repeat("a", 40)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: fixture(head)}, nil
	})
	mux.Handle(codev1beta2connect.MergeRequestReviewServiceListReviewsProcedure, http.NotFoundHandler())
	server := &queueServer{queued: head, onto: "main", list: queueEntries()}
	serveQueue(t, mux, server)
	queue := "merge --id mr_1 --queue --expected-head-oid " + head
	for args, want := range map[string]string{
		"merge --id mr_1 --jump":            "Moved mr_1 to the front of the main merge queue\n",
		queue:                               "Queued mr_1 to merge into main\n",
		queue + " --expected-base-ref main": "Queued mr_1 to merge into main\n",
		"merge --id mr_1 --dequeue":         "Removed mr_1 from the main merge queue\n",
		// The place in line is the row's index, an entry is named by its merge request where it is tested with one, and
		// an entry a CI job queued names its workflow where a member's shows the member's ID.
		"queue list --branch main": "1\tmr_0\tpassed\tother\trun_1\tu_1\t-\n2\tmr_1\ttesting (stale)\tfeature\t-\tci job .depot/workflows/ci.yml\tmr_0\n",
		"view --id mr_1":           "Queue: testing, position 2\n",
	} {
		if out, err := execute(t, strings.Fields(args)...); err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %q %v", args, out, err)
		}
	}
	// Behind only an entry that is already merging, a jump has nothing to move.
	server.list.Entries[0].State = code.MergeQueueEntry_STATE_LANDING
	if out, err := execute(t, "merge", "--id", "mr_1", "--jump"); err != nil || out != "mr_1 is already at the front of the main merge queue\n" {
		t.Errorf("a jump that moved nothing: %q %v", out, err)
	}
	out, err := execute(t, "queue", "list", "--branch", "main", "--json")
	for _, want := range []string{`"position": 70`, `"testedWithEntryIds"`, `"stale": true`, `"failedChecks"`, `"REASON_TIMED_OUT"`} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("--json lost %s: %q %v", want, out, err)
		}
	}
	for args, want := range map[string]string{
		queue + " --squash":                                     "--squash does not apply to --queue",
		queue + " --rebase":                                     "--rebase does not apply to --queue",
		"merge --id mr_1 --queue":                               "--id with --queue requires --expected-head-oid",
		"merge --id mr_1 --queue --expected-head-oid HEAD":      "must be a lowercase hexadecimal",
		"merge --id mr_1 --dequeue --expected-head-oid " + head: "--expected-head-oid does not apply to --dequeue or --jump",
		"merge --id mr_1 --jump --expected-base-ref main":       "--expected-base-ref does not apply to --dequeue or --jump",
	} {
		if out, err := execute(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %q %v", args, out, err)
		}
	}
}

// A merge request whose head is not the reviewed one is not queued, as a direct merge refuses it.
func TestQueueRefusesAHeadNobodyReviewed(t *testing.T) {
	local := checkout(t)
	mux := apiServer(t)
	pushed := strings.Repeat("b", 40)
	// heads are the heads the next lookups report, the last one repeating; waiting marks a request to queue it later,
	// and moved is the branch every lookup after the first reports it retargeted to.
	heads, waiting, moved, reads := []string{pushed}, false, "", 0
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		mr := fixture(heads[0])
		if len(heads) > 1 {
			heads = heads[1:]
		}
		if waiting {
			mr.QueueWhenReady = &code.QueueWhenReady{}
		}
		if reads++; reads > 1 && moved != "" {
			mr.BaseRef = moved
		}
		return &code.GetMergeRequestResponse{MergeRequest: mr}, nil
	})
	server := &queueServer{queued: pushed, onto: "main"}
	serveQueue(t, mux, server)
	for _, args := range [][]string{
		{"merge", "--queue"},
		{"merge", "feature", "--queue"},
		{"merge", "--id", "mr_1", "--queue", "--expected-head-oid", local},
	} {
		out, err := execute(t, args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "is at "+pushed+", not the "+local+" you reviewed; nothing was queued") || len(server.calls) != 0 {
			t.Fatalf("%v: %q %v, calls %v", args, out, err, server.calls)
		}
	}
	if out, err := execute(t, "merge", "--queue", "--expected-head-oid", local); err == nil || out != "" || !strings.Contains(err.Error(), "requires --id") {
		t.Fatalf("branch mode took an expected head: %q %v", out, err)
	}
	heads = []string{local}
	if out, err := execute(t, "merge", "--id", "mr_1", "--queue", "--expected-head-oid", local, "--expected-base-ref", "release"); err == nil || out != "" || !strings.Contains(err.Error(), `merges into "main", not "release"; nothing was queued`) || len(server.calls) != 0 {
		t.Fatalf("retargeted: %q %v, calls %v", out, err, server.calls)
	}
	// The API is told the reviewed head, so a push after the lookup is its refusal: nothing is queued or removed.
	for _, tc := range []struct {
		name, queued, head, out, refused string
	}{
		{name: "reviewed head", queued: local, head: local, out: "Queued mr_1 to merge into main\n"},
		{name: "request", head: local, out: "mr_1 will be queued to merge into main once its rules are met\n"},
		{name: "pushed after the lookup", queued: pushed, head: pushed, refused: "moved past the " + local + " you reviewed; nothing was queued"},
		{name: "request, pushed after the lookup", head: pushed, refused: "moved past the " + local + " you reviewed; nothing was queued"},
	} {
		server.queued, server.head, server.calls = tc.queued, tc.head, nil
		out, err := execute(t, "merge", "--queue")
		refused := err != nil && tc.refused != "" && strings.Contains(err.Error(), tc.refused) && connect.CodeOf(err) == connect.CodeAborted
		if out != tc.out || (err != nil) != refused || (tc.refused != "") != refused || strings.Join(server.calls, ",") != "enqueue "+local {
			t.Errorf("%s: %q %v, calls %v", tc.name, out, err, server.calls)
		}
	}
}

// The API is told the destination that was read, so a retarget after the lookup is its refusal, said apart from a
// moved head and never passed off as one: nothing is queued, so nothing is taken back out.
func TestQueueRefusesADestinationChangedSinceTheLookup(t *testing.T) {
	head := checkout(t)
	mux := apiServer(t)
	pushed := strings.Repeat("b", 40)
	reads, later, unreadable := 0, head, false
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		mr := fixture(head)
		if reads++; reads > 1 {
			if unreadable {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("down"))
			}
			mr.BaseRef, mr.HeadOid = "release", later
		}
		return &code.GetMergeRequestResponse{MergeRequest: mr}, nil
	})
	server := &queueServer{queued: head, onto: "release", base: "release"}
	serveQueue(t, mux, server)
	for _, tc := range []struct {
		name, later string
		unreadable  bool
		want        string
	}{
		{name: "retargeted", later: head, want: `mr_1 now merges into "release", not "main"; nothing was queued`},
		{name: "retargeted and pushed", later: pushed, want: "moved past the " + head + ` you reviewed and now merges into "release", not "main"; nothing was queued`},
		{name: "second read fails", unreadable: true, want: "its head moved or its destination changed; nothing was queued"},
	} {
		reads, later, unreadable, server.calls = 0, tc.later, tc.unreadable, nil
		out, err := execute(t, "merge", "--queue")
		if err == nil || out != "" || connect.CodeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), tc.want) || strings.Join(server.calls, ",") != "enqueue "+head {
			t.Errorf("%s: %q %v, calls %v", tc.name, out, err, server.calls)
		}
	}
}

// With --repo and no organization selected, as in a CI job, the default branch is still found.
func TestQueueListFindsTheDefaultBranchWithNoOrganization(t *testing.T) {
	t.Chdir(t.TempDir())
	mux := apiServer(t)
	orgless(t, mux, codev1beta2connect.CodeServiceGetRepositoryProcedure, func(req *code.GetRepositoryRequest) (*code.GetRepositoryResponse, error) {
		if req.GetRepositoryId() != "repo" {
			t.Errorf("wrong repository lookup: %v", req)
		}
		return &code.GetRepositoryResponse{Repository: &code.Repository{RepositoryId: "repo", Name: "widgets", DefaultBranch: "trunk"}}, nil
	})
	orgless(t, mux, codev1beta2connect.MergeQueueServiceListMergeQueueEntriesProcedure, func(req *code.ListMergeQueueEntriesRequest) (*code.ListMergeQueueEntriesResponse, error) {
		if req.RepositoryId != "repo" || req.BaseBranch != "trunk" {
			t.Errorf("wrong list: %v", req)
		}
		return queueEntries(), nil
	})
	if out, err := executeInJob(t, "queue", "list", "--repo", "repo"); err != nil || !strings.HasPrefix(out, "1\tmr_0\tpassed") {
		t.Fatalf("got %q %v", out, err)
	}
}

// The queue read of view is optional: only an API without merge queues is passed over in silence.
func TestViewSurvivesAMergeQueueThatCannotBeRead(t *testing.T) {
	head := checkout(t)
	mux := apiServer(t)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		return &code.GetMergeRequestResponse{MergeRequest: fixture(head)}, nil
	})
	mux.Handle(codev1beta2connect.MergeRequestReviewServiceListReviewsProcedure, http.NotFoundHandler())
	var refusal connect.Code
	var slow chan struct{}
	rpc(t, mux, codev1beta2connect.MergeQueueServiceListMergeQueueEntriesProcedure, func(*code.ListMergeQueueEntriesRequest) (*code.ListMergeQueueEntriesResponse, error) {
		if slow != nil {
			<-slow
		}
		return nil, connect.NewError(refusal, errors.New("refused"))
	})
	view := func() (string, string) {
		t.Helper()
		cmd := NewCmdMR()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out, notes bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&notes)
		cmd.SetArgs([]string{"view", "--repo", "repo", "--org", "test-org", "--token", "local-test-token"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("view failed: %v", err)
		}
		return out.String(), notes.String()
	}
	want := "mr_1: Test change\nState: open\nHead: feature (" + head + ")\nBase: main\n" + linkLine("mr_1") + "\nDescription\n"
	refusal = connect.CodeUnimplemented
	if out, notes := view(); out != want || notes != "" {
		t.Fatalf("no merge queue API: %q, notes %q", out, notes)
	}
	refusal = connect.CodeUnavailable
	if out, notes := view(); out != want || notes != "Merge queue could not be read: unavailable: refused\n" {
		t.Fatalf("unavailable: %q, notes %q", out, notes)
	}
	// A read that never answers is given up on.
	standingsTimeout = 50 * time.Millisecond
	t.Cleanup(func() { standingsTimeout = 10 * time.Second })
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	slow = stall
	if out, notes := view(); out != want || !strings.HasPrefix(notes, "Merge queue could not be read: ") {
		t.Fatalf("stalled: %q, notes %q", out, notes)
	}
}

func TestViewShowsARequestToQueueOnceRulesAreMet(t *testing.T) {
	head := checkout(t)
	mux := apiServer(t)
	rpc(t, mux, codev1beta2connect.MergeRequestServiceGetMergeRequestProcedure, func(*code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
		mr := fixture(head)
		mr.QueueWhenReady = &code.QueueWhenReady{RequestedBy: &code.MergeRequestActor{Kind: code.MergeRequestActor_KIND_USER, Id: "u_1"}}
		return &code.GetMergeRequestResponse{MergeRequest: mr}, nil
	})
	serveQueue(t, mux, &queueServer{})
	if out, err := execute(t, "view"); err != nil || !strings.Contains(out, "\nQueue: will be queued once its rules are met\n") {
		t.Fatalf("got %q %v", out, err)
	}
	if out, err := execute(t, "view", "--json"); err != nil || !strings.Contains(out, `"queueWhenReady"`) {
		t.Fatalf("--json lost the request: %q %v", out, err)
	}
}

// A branch no merge queue rule covers is not an empty queue: the list says so, and still shows entries leaving it.
func TestQueueListSaysWhenABranchHasNoMergeQueue(t *testing.T) {
	mux := apiServer(t)
	var list *code.ListMergeQueueEntriesResponse
	rpc(t, mux, codev1beta2connect.MergeQueueServiceListMergeQueueEntriesProcedure, func(*code.ListMergeQueueEntriesRequest) (*code.ListMergeQueueEntriesResponse, error) {
		return list, nil
	})
	yes, no := true, false
	leaving := []*code.MergeQueueEntry{{EntryId: "mqe_1", MergeRequestId: "mr_1", State: code.MergeQueueEntry_STATE_TESTING, SourceBranch: "feature", EnqueuedByUserId: "u_1"}}
	const none = "main has no merge queue. Add the merge queue rule to an active ruleset that covers main.\n"
	const row = "1\tmr_1\ttesting\tfeature\t-\tu_1\t-\n"
	for _, tc := range []struct {
		name          string
		attached      *bool
		entries       []*code.MergeQueueEntry
		recent        []*code.MergeQueueEntry
		out, note, js string
	}{
		{name: "attached and empty", attached: &yes, note: "The main merge queue is empty\n", js: `"attached":true`},
		{name: "not attached and empty", attached: &no, note: none, js: `"attached":false`},
		{name: "not attached, entries leaving", attached: &no, entries: leaving, out: row, note: none, js: `"attached":false`},
		{name: "older API, empty", note: "The main merge queue is empty\n"},
		{name: "older API, entries", entries: leaving, out: row},
		// What emptied the merge queue is said, not only that it is empty; an entry that merged or was cancelled is not.
		{name: "emptied by a deleted branch", attached: &yes, recent: []*code.MergeQueueEntry{
			{MergeRequestId: "mr_2", SourceBranch: "fix", State: code.MergeQueueEntry_STATE_FAILED, FailureReason: "base_branch_missing", FailureMessage: "Base branch main was deleted"},
			{MergeRequestId: "mr_3", SourceBranch: "old", State: code.MergeQueueEntry_STATE_FAILED, FailureReason: "ci_failed"},
			{MergeRequestId: "mr_4", State: code.MergeQueueEntry_STATE_LANDED},
		}, note: "The main merge queue is empty\nRemoved mr_2 (fix): Base branch main was deleted\nRemoved mr_3 (old): ci_failed\n", js: `"attached":true`},
	} {
		list = &code.ListMergeQueueEntriesResponse{Attached: tc.attached, Entries: tc.entries, RecentEntries: tc.recent}
		var out, note bytes.Buffer
		cmd := NewCmdMR()
		cmd.SetOut(&out)
		cmd.SetErr(&note)
		cmd.SetArgs([]string{"queue", "list", "--branch", "main", "--repo", "repo", "--org", "test-org", "--token", "local-test-token"})
		if err := cmd.Execute(); err != nil || out.String() != tc.out || note.String() != tc.note {
			t.Errorf("%s: stdout %q, stderr %q, %v", tc.name, out.String(), note.String(), err)
		}
		js, err := execute(t, "queue", "list", "--branch", "main", "--json")
		if compact := strings.NewReplacer(" ", "", "\n", "").Replace(js); err != nil || strings.Contains(compact, `"attached"`) != (tc.js != "") || !strings.Contains(compact, tc.js) {
			t.Errorf("%s: json %q %v", tc.name, js, err)
		}
	}
}
