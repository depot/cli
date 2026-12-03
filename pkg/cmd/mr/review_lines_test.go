package mr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

func linesFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "comments.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReviewSendsLineCommentsWithTheReviewInOneCall(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	s := newReviewServer(t, head)
	s.current.BaseOid = base
	file := linesFile(t, `[{"path": "a.go", "line": 7, "body": "Why?"}, {"path": "dir/b.go", "side": "old", "startLine": 3, "line": 5, "body": "Keep this"}]`)
	// Line comments stand in for the summary, whatever the verdict.
	out, err := executeWithoutRepo(t, "review", "--id", "mr_1", "--request-changes", "--line-comments", file)
	if err != nil || out != "Requested changes on mr_1 at "+head+" with 2 line comments (review rev_1)\n" || len(s.seen) != 1 {
		t.Fatalf("%q, %v, %v", out, err, s.seen)
	}
	got := s.seen[0].LineComments
	first := &code.MergeRequestCommentAnchor{BaseOid: base, HeadOid: head, Path: "a.go", Side: code.MergeRequestCommentAnchor_SIDE_NEW, StartLine: 7, EndLine: 7}
	second := &code.MergeRequestCommentAnchor{BaseOid: base, HeadOid: head, Path: "dir/b.go", Side: code.MergeRequestCommentAnchor_SIDE_OLD, StartLine: 3, EndLine: 5}
	if len(got) != 2 || got[0].Body != "Why?" || !sameCommentAnchor(got[0].Anchor, first) || got[1].Body != "Keep this" || !sameCommentAnchor(got[1].Anchor, second) || s.seen[0].PendingReviewId != "" {
		t.Fatalf("sent %v", s.seen[0])
	}
	// A base that moved since the diff was read refuses the review before anything is sent.
	if out, err = executeWithoutRepo(t, "review", "--id", "mr_1", "--approve", "--line-comments", file, "--expected-base-oid", strings.Repeat("c", 40)); err == nil || out != "" || !strings.Contains(err.Error(), "base is no longer") || len(s.seen) != 1 {
		t.Fatalf("%q, %v, %v", out, err, s.seen)
	}
	if _, err = executeWithoutRepo(t, "review", "--id", "mr_1", "--approve", "--line-comments", file, "--expected-base-oid", base); err != nil {
		t.Fatal(err)
	}
	// The comments are anchored to the commit the reviewer names, which the API checks against the current head.
	if _, err = executeWithoutRepo(t, "review", "--id", "mr_1", "--comment", "--body", "note", "--line-comments", file, "--expected-head-oid", head); err != nil || s.seen[2].LineComments[0].Anchor.HeadOid != head {
		t.Fatalf("%v, %v", err, s.seen[2])
	}
}

// An API from before line comments stores the review and drops them: the CLI says so instead of reporting success.
func TestReviewSaysWhenTheAPIStoredTheReviewWithoutItsLineComments(t *testing.T) {
	s := newReviewServer(t, strings.Repeat("a", 40))
	s.older = true
	file := linesFile(t, `[{"path": "a.go", "line": 1, "body": "x"}]`)
	for _, retry := range [][]string{nil, {"--request-key", "retry-1"}} {
		out, err := executeWithoutRepo(t, append([]string{"review", "--id", "mr_1", "--approve", "--line-comments", file}, retry...)...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "review rev_1 was stored with 0 line comments, not the 1 sent") {
			t.Fatalf("%v: %q, %v", retry, out, err)
		}
	}
}

func TestReviewChecksTheLineCommentsFileBeforeAnyCall(t *testing.T) {
	s := newReviewServer(t, strings.Repeat("a", 40))
	many := "[" + strings.Repeat(`{"path": "a.go", "line": 1, "body": "x"},`, maxLineComments) + `{"path": "a.go", "line": 1, "body": "x"}]`
	for _, c := range []struct{ content, want string }{
		{`{"path": "a.go"}`, "is not a JSON list of comments"},
		{`[]`, "takes 1 to 100 comments, not 0"},
		{many, "takes 1 to 100 comments, not 101"},
		{`[{"path": "a.go", "line": 1, "body": "x"}] []`, "more than one JSON value"},
		{`[{"path": "a.go", "line": 1, "body": "x", "headOid": "abc"}]`, "unknown field"},
		{`[{"line": 1, "body": "x"}]`, "entry 1: path must be"},
		{`[{"path": "a.go", "line": 1, "body": "x"}, {"path": "a.go", "line": 1, "side": "left", "body": "x"}]`, "entry 2: side must be"},
		{`[{"path": "a.go", "body": "x"}]`, "entry 1: line must be 1 or later"},
		{`[{"path": "a.go", "startLine": 4, "line": 2, "body": "x"}]`, "startLine must not come after it"},
		{`[{"path": "a.go", "line": 1, "body": "  "}]`, "entry 1: body must not be blank"},
	} {
		out, err := executeWithoutRepo(t, "review", "--id", "mr_1", "--approve", "--line-comments", linesFile(t, c.content))
		if err == nil || out != "" || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%.60s: %q, %v", c.content, out, err)
		}
	}
	file := linesFile(t, `[{"path": "a.go", "line": 1, "body": "x"}]`)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--line-comments", file, "--pending"}, "none of the others can be"},
		{[]string{"--line-comments", file, "--pending-review-id", "rev_9"}, "none of the others can be"},
		{[]string{"--line-comments", "-", "--body-file", "-"}, "cannot both read standard input"},
		{[]string{"--expected-base-oid", strings.Repeat("b", 40)}, "--expected-base-oid goes with --line-comments"},
		{[]string{"--line-comments", file, "--expected-base-oid", "main"}, "--expected-base-oid goes with --line-comments"},
		{[]string{"--line-comments", filepath.Join(t.TempDir(), "missing.json")}, "failed to read --line-comments"},
	} {
		out, err := executeWithoutRepo(t, append([]string{"review", "--id", "mr_1", "--approve"}, c.args...)...)
		if err == nil || out != "" || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: %q, %v", c.args, out, err)
		}
	}
	if len(s.seen) != 0 {
		t.Fatalf("invalid input reached the API: %v", s.seen)
	}
}
