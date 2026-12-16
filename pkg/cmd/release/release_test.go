package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(args ...string) (string, error) {
	cmd := NewCmdRelease()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(append([]string{"--repo", "team/service"}, args...))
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
				{"create v1 --draft", "POST " + root, `{"draft":true,"tag_name":"v1"}`, `{"id":42,"draft":true}`},
				{"upload 42 " + file, "POST /api/uploads/repos/team/service/releases/42/assets?name=one%2Btwo.zip", "data", `{"name":"one+two.zip"}`},
				{"list", "GET " + root + "?page=1", "", "[]"},
				{"view 42", "GET " + root + "/42", "", `{"id":42,"draft":true}`},
				{"edit 42 --draft=false --prerelease --latest=false", "PATCH " + root + "/42", `{"draft":false,"make_latest":false,"prerelease":true}`, `{"id":42,"prerelease":true}`},
				{"edit 42 --prerelease=false --latest", "PATCH " + root + "/42", `{"make_latest":true,"prerelease":false}`, latest},
				{"view", "GET " + root + "/latest", "", latest},
				{"delete 42 --yes", "DELETE " + root + "/42", "", `{"deleted":true}`},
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
		"create v1 --latest --draft":    "--latest requires",
		"edit 42 --latest --prerelease": "--latest requires",
		"edit 42":                       "at least one field",
		"delete 42 --yes=false":         "--yes",
		"view 0":                        "positive release number",
		"list -o xml":                   "--output",
	} {
		if _, err := run(strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}
