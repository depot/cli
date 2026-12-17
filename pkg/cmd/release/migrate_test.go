package release

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMigratePreview(t *testing.T) {
	t.Setenv("DEPOT_TOKEN", "depot-secret")
	t.Setenv("GH_TOKEN", "github-secret")
	t.Setenv("DEPOT_API_URL", "https://depot.test")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	const releases = "/repos/upstream/tool/releases"
	pages := map[string]string{
		releases + "?per_page=100&page=1": `[
 {"id":1,"tag_name":"v9.0.0","published_at":"2025-01-01T00:00:00Z"},
 {"id":2,"tag_name":"production","published_at":"2026-01-01T00:00:00Z"},
 {"id":3,"tag_name":"v2.0.0","published_at":"2026-06-01T00:00:00Z","draft":true},
 {"id":4,"tag_name":"v3.0.0-beta.1","published_at":"2026-05-01T00:00:00Z"},
 {"id":5,"tag_name":"v4.0.0","published_at":"2026-04-01T00:00:00Z","prerelease":true}]`,
		releases + "?per_page=100&page=2": `[
 {"id":6,"tag_name":"v1.0.0","published_at":"2026-01-01T00:00:00Z","assets":[{"id":999}]},
 {"id":7,"tag_name":"worker/v1.0.0","published_at":"2024-01-01T00:00:00Z"},
 {"id":8,"tag_name":"worker/v2.0","published_at":"2024-02-01T00:00:00Z"}]`,
		releases + "/6/assets?per_page=100&page=1": `[{"id":60,"state":"uploaded","name":"skip","size":12},{"id":62,"state":"starter","name":"failed","size":8}]`,
		releases + "/6/assets?per_page=100&page=2": `[{"id":61,"state":"uploaded","name":"tool","size":4294967296,"digest":"sha256:abc","url":"secret"}]`,
	}
	dest := "repo-id"
	calls := 0
	http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" {
			return nil, fmt.Errorf("unexpected method %s", r.Method)
		}
		h := http.Header{}
		var body string
		switch r.URL.Host {
		case "depot.test":
			if r.URL.Path != "/api/v3/repos/team/service" || r.Header.Get("Authorization") != "Bearer depot-secret" {
				return nil, fmt.Errorf("unexpected destination request")
			}
			body = fmt.Sprintf(`{"node_id":%q}`, dest)
		case "api.github.com":
			calls++
			if r.Header.Get("Authorization") != "Bearer github-secret" {
				return nil, fmt.Errorf("wrong GitHub token")
			}
			body = pages[r.URL.RequestURI()]
			if body == "" {
				return nil, fmt.Errorf("unexpected request %s", r.URL)
			}
			if r.URL.Query().Get("page") == "1" {
				h.Set("Link", `<https://api.github.com/next>; rel="next"`)
			}
		default:
			return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for _, tc := range []struct {
		flags, ids string
		latest     int64
	}{
		{"", "[6 2 1 8 7]", 6},
		{"--semver", "[6 1]", 6},
		{"--keep-latest", "[6 2 1 8 7]", 0},
		{"--semver --tag-prefix worker/v", "[7]", 7},
		{"--exclude-release 6 --limit 1", "[2]", 2},
		{"--include-prereleases --semver --limit 2", "[4 5]", 0},
		{"--since 2025-01-01 --before 2026-01-01", "[1]", 1},
	} {
		out, err := run(append([]string{"migrate", "upstream/tool", "--metadata-only", "-o", "json"}, strings.Fields(tc.flags)...)...)
		var m migration
		if err != nil || json.Unmarshal([]byte(out), &m) != nil {
			t.Fatalf("%s: %v %s", tc.flags, err, out)
		}
		var ids []int64
		for _, r := range m.Releases {
			ids = append(ids, r.ID)
			if len(r.Assets) != 0 {
				t.Fatal(out)
			}
		}
		if fmt.Sprint(ids) != tc.ids || m.Latest != tc.latest {
			t.Fatalf("%s: %s", tc.flags, out)
		}
	}
	path := filepath.Join(t.TempDir(), "selection.json")
	out, err := run("migrate", "https://user:secret@github.com/Upstream/tool.git", "--limit", "1", "--exclude-asset", "60", "--manifest", path, "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"asset_count": 1`, `"total_bytes": 4294967296`, `"latest_release_id": 6`, `"id": 61`, `"digest": "sha256:abc"`} {
		if !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "secret") || strings.Contains(out, "secret") {
		t.Fatalf("manifest or preview leaked credentials or failed: %v", err)
	}
	if (migration{}).save(path) == nil {
		t.Fatal("overwrote existing manifest")
	}
	previous := calls
	pages[releases+"?per_page=100&page=1"] = `[{"id":100,"tag_name":"new","published_at":"2027-01-01T00:00:00Z"}]`
	replay, err := run("migrate", "upstream/tool", "--manifest", path, "-o", "json")
	if err != nil || replay != out || calls != previous {
		t.Fatalf("selection changed: %v %s", err, replay)
	}
	human, err := run("migrate", "upstream/tool", "--manifest", path)
	if err != nil || !strings.Contains(human, "4294967296 bytes") || !strings.Contains(human, `Intended latest: "v1.0.0"`) {
		t.Fatal(err, human)
	}
	if _, err := run("migrate", "upstream/tool", "--manifest", path, "--limit", "1"); err == nil {
		t.Fatal("accepted filters on replay")
	}
	dest = "another"
	if _, err := run("migrate", "upstream/tool", "--manifest", path); err == nil {
		t.Fatal("accepted changed destination")
	}
}

func TestMigrateStability(t *testing.T) {
	for tag, want := range map[string]bool{
		"worker/v2.0.0-rc.1": false, "tool-1.0.0-beta": false, "v1.2-beta.1": false,
		"production-2026-12-17": true, "v1.2.3+build-1": true,
	} {
		if (selection{}).stable(githubRelease{Tag: tag}) != want {
			t.Errorf("unexpected stability for %s", tag)
		}
	}
}

func TestMigrateRedirectAndRateLimit(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	const api = "https://api.github.com"
	for _, tc := range []struct{ location, want string }{
		{api + "/repositories/1/releases", "rate limit reached"},
		{"https://other.example/releases", "HTTP 301"},
		{"http://api.github.com/releases", "HTTP 301"},
	} {
		http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "api.github.com" || r.URL.Scheme != "https" || r.Header.Get("Authorization") != "Bearer test" {
				t.Fatalf("unexpected redirect or credentials at %s", r.URL)
			}
			resp := &http.Response{StatusCode: 301, Header: make(http.Header), Body: http.NoBody}
			if r.URL.Path == "/old" {
				resp.Header.Set("Location", tc.location)
			} else {
				resp.StatusCode = 403
				resp.Header.Set("X-RateLimit-Remaining", "0")
			}
			return resp, nil
		})
		_, err := githubPages[githubRelease](t.Context(), api+"/old", "test")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", tc.location, err)
		}
	}
}
