package release

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
	"github.com/depot/cli/pkg/proto/depot/git/v1/gitv1connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func run(args ...string) (string, error) {
	return execute(append([]string{"--repo", "team/service"}, args...)...)
}
func execute(args ...string) (string, error) {
	cmd := NewCmdRelease()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestReleaseRequests(t *testing.T) {
	file := filepath.Join(t.TempDir(), "one+two.zip")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	const root = "/api/v3/repos/team/service/releases"
	const latest = `{"id":42,"tag_name":"v1","latest":true,"assets":[{"name":"file"}]}`
	for _, token := range []string{"ci-job", "organization"} {
		t.Run(token, func(t *testing.T) {
			t.Setenv("DEPOT_TOKEN", token)
			t.Setenv("DEPOT_ORG_ID", "")
			for _, tc := range []struct {
				args, request, body, response string
			}{
				{"generate-notes worker/v2 --target main --tag-prefix worker/ --previous-tag worker/v1", "POST " + root + "/generate-notes", `{"previous_tag_name":"worker/v1","tag_name":"worker/v2","tag_prefix":"worker/","target_commitish":"main"}`, `{"name":"worker/v2","body":"* New work (#42)"}`},
				{"create worker/v2 --draft --generate-notes --tag-prefix worker/ --notes Intro", "POST " + root, `{"body":"Intro","draft":true,"generate_release_notes":true,"tag_name":"worker/v2","tag_prefix":"worker/"}`, `{"id":42,"draft":true}`},
				{"create v1 --draft", "POST " + root, `{"draft":true,"tag_name":"v1"}`, `{"id":42,"draft":true}`},
				{"upload --number 42 " + file, "POST /api/uploads/repos/team/service/releases/42/assets?name=one%2Btwo.zip", "data", `{"name":"one+two.zip"}`},
				{"list", "GET " + root + "?page=1", "", "[]"},
				{"view --number 42", "GET " + root + "/42", "", `{"id":42,"draft":true}`},
				{"edit --number 42 --draft=false --prerelease --latest=false", "PATCH " + root + "/42", `{"draft":false,"make_latest":false,"prerelease":true}`, `{"id":42,"prerelease":true}`},
				{"edit --number 42 --prerelease=false --latest", "PATCH " + root + "/42", `{"make_latest":true,"prerelease":false}`, latest},
				{"view", "GET " + root + "/latest", "", latest},
				{"delete --number 42 --yes", "DELETE " + root + "/42", "", `{"deleted":true}`},
			} {
				t.Run(tc.args, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if got := r.Method + " " + r.RequestURI; got != tc.request {
							t.Errorf("request %s", got)
						}
						if r.Header.Get("Authorization") != "Bearer "+token {
							t.Error("wrong credential")
						}
						data, err := io.ReadAll(r.Body)
						if err != nil || string(data) != tc.body {
							t.Errorf("body %q, want %q: %v", data, tc.body, err)
						}
						if tc.body != "" && r.ContentLength != int64(len(tc.body)) {
							t.Errorf("Content-Length %d, want %d", r.ContentLength, len(tc.body))
						}
						if r.Method == "DELETE" {
							w.WriteHeader(204)
							return
						}
						fmt.Fprint(w, tc.response)
					}))
					defer server.Close()
					t.Setenv("DEPOT_API_URL", server.URL)
					out, err := run(append(strings.Fields(tc.args), "-o", "json")...)
					var compact bytes.Buffer
					if err != nil || json.Compact(&compact, []byte(out)) != nil || compact.String() != tc.response {
						t.Fatalf("%q: %v", out, err)
					}
				})
			}
		})
	}
}

func TestGenerateNotesMarkdown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"name":"v2","body":"* New work (#42)"}`)
	}))
	defer server.Close()
	t.Setenv("DEPOT_API_URL", server.URL)
	t.Setenv("DEPOT_TOKEN", "writer")
	if out, err := run("generate-notes", "v2"); err != nil || out != "* New work (#42)\n" {
		t.Fatalf("%q: %v", out, err)
	}
}

func TestRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"message":"write access required"}`)
	}))
	defer server.Close()
	t.Setenv("DEPOT_API_URL", server.URL)
	t.Setenv("DEPOT_TOKEN", "reader")
	if out, err := run("edit", "42", "--latest"); err == nil || !strings.Contains(err.Error(), "403 Forbidden: write access required") || out != "" {
		t.Fatalf("%q: %v", out, err)
	}
}

func TestInvalidFlags(t *testing.T) {
	for args, want := range map[string]string{
		"create v1 --tag-prefix v":               "require --generate-notes",
		"create v1 --previous-tag v0":            "require --generate-notes",
		"create v1 --latest --draft":             "--latest requires",
		"edit --number 42 --latest --prerelease": "--latest requires",
		"edit --number 42":                       "at least one field",
		"delete --number 42 --yes=false":         "--yes",
		"view --number 0":                        "positive release number",
		"list -o xml":                            "--output",
	} {
		if _, err := run(strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestInferredDraftWorkflow(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://org.code.depot.dev/alias"}} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEPOT_TOKEN", "job")
	t.Setenv("DEPOT_ORG_ID", "org")
	mux := http.NewServeMux()
	const path = gitv1connect.RepositoryServiceResolveProcedure
	mux.Handle(path, connect.NewUnaryHandler(path, func(_ context.Context, req *connect.Request[gitv1.ResolveRequest]) (*connect.Response[gitv1.ResolveResponse], error) {
		if req.Msg.Repository.GetName() != "alias" || req.Header().Get("Authorization") != "Bearer job" {
			t.Error("wrong remote or credential")
		}
		return connect.NewResponse(&gitv1.ResolveResponse{Repository: &gitv1.Repository{Id: "repo", CanonicalName: "service", OrgId: "org"}}), nil
	}))
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	defer server.Close()
	t.Setenv("DEPOT_API_URL", server.URL)
	const root = "/api/v3/repos/org/service/releases"
	const uploads = "/api/uploads/repos/org/service/releases/42/assets"
	const draft = `{"tag_name":"v1.0","id":42,"draft":true}`
	var mu sync.Mutex
	var requests []string
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer job" || r.Header.Get("X-Depot-Org") != "org" {
			t.Error("wrong headers")
		}
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.RequestURI+" "+string(data))
		switch r.URL.Path {
		case root:
			if r.Method == "POST" {
				fmt.Fprint(w, draft)
				return
			}
			if r.URL.Query().Get("page") == "1" {
				fmt.Fprint(w, "["+strings.Repeat("{},", 99)+"{}]")
				return
			}
			fmt.Fprint(w, "["+draft+"]")
		case uploads:
			fmt.Fprintf(w, `{"name":%q}`, r.URL.Query().Get("name"))
		case root + "/42":
			fmt.Fprint(w, `{"id":42,"latest":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	for _, file := range []string{"a", "b"} {
		if err := os.WriteFile(file, []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := execute("create", "v1.0", "--draft"); err != nil {
		t.Fatal(err)
	}
	out, err := execute("upload", "v1.0", "a", "b", "-o", "json")
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, []byte(out)) != nil || compact.String() != `[{"name":"a"},{"name":"b"}]` {
		t.Fatalf("%q: %v", out, err)
	}
	if _, err := execute("edit", "v1.0", "--draft=false", "--latest"); err != nil {
		t.Fatal(err)
	}
	first, second := "GET "+root+"?per_page=100&page=1 ", "GET "+root+"?per_page=100&page=2 "
	want := []string{"POST " + root + ` {"draft":true,"tag_name":"v1.0"}`, first, second, "POST " + uploads + "?name=a a", "POST " + uploads + "?name=b b", first, second, "PATCH " + root + `/42 {"draft":false,"make_latest":true}`}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests %q", requests)
	}
}

func TestNumericTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/repos/team/service/releases":
			fmt.Fprint(w, `[{"tag_name":"42","id":7}]`)
		case "GET /api/v3/repos/team/service/releases/7":
			fmt.Fprint(w, `{"tag_name":"42","id":7}`)
		case "DELETE /api/v3/repos/team/service/releases/7":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DEPOT_API_URL", server.URL)
	t.Setenv("DEPOT_TOKEN", "test")
	if out, err := run("view", "42"); err != nil || !strings.Contains(out, "42") {
		t.Fatalf("%q: %v", out, err)
	}
	if out, err := run("delete", "42", "--yes"); err != nil || out != "Deleted release 7\n" {
		t.Fatalf("%q: %v", out, err)
	}
	if _, err := run("delete", "7", "--yes"); err == nil || !strings.Contains(err.Error(), "no release found") {
		t.Fatalf("missing tag: %v", err)
	}
}
