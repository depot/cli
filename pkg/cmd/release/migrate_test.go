package release

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	rpc "github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMigratePreview(t *testing.T) {
	t.Setenv("DEPOT_TOKEN", "depot-secret")
	t.Setenv("GH_TOKEN", "github-secret")
	t.Setenv("DEPOT_API_URL", "https://depot.test")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	dest := "repo-id"
	server := &previewServer{upstreamID: "99"}
	mux := http.NewServeMux()
	mux.Handle(rpc.NewReleaseMigrationServiceHandler(server))
	mux.Handle(rpc.NewReleaseServiceHandler(&importServer{t: t}))
	http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "depot.test" || r.Header.Get("Authorization") != "Bearer depot-secret" {
			return nil, fmt.Errorf("unexpected request %s", r.URL)
		}
		w := httptest.NewRecorder()
		if r.URL.Path == "/api/v3/repos/team/service" {
			fmt.Fprintf(w, `{"node_id":%q}`, dest)
		} else {
			mux.ServeHTTP(w, r)
		}
		return w.Result(), nil
	})
	if _, err := run("migrate", "upstream/tool"); err == nil {
		t.Fatal("accepted explicit source")
	}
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
		out, err := run(append([]string{"migrate", "--metadata-only", "-o", "json"}, strings.Fields(tc.flags)...)...)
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
	server.repeatAsset = true
	if _, err := run("migrate", "--limit", "1", "--exclude-asset", "60"); err == nil || !strings.Contains(err.Error(), "duplicate asset") {
		t.Fatalf("expected repeated asset rejection: %v", err)
	}
	server.repeatAsset = false
	path := filepath.Join(t.TempDir(), "selection.json")
	out, err := run("migrate", "--limit", "1", "--exclude-asset", "60", "--manifest", path, "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"asset_count": 1`, `"total_bytes": 4294967296`, `"latest_release_id": 6`, `"id": 61`, `"digest": "sha256:abcaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`} {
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
	previous := server.calls
	server.upstreamID = "100"
	replay, err := run("migrate", "--manifest", path, "-o", "json")
	if err != nil || replay != out || server.calls != previous {
		t.Fatalf("selection changed: %v %s", err, replay)
	}
	human, err := run("migrate", "--manifest", path)
	if err != nil || !strings.Contains(human, "4294967296 bytes") || !strings.Contains(human, `Intended latest: "v1.0.0"`) {
		t.Fatal(err, human)
	}
	if _, err := run("migrate", "--manifest", path, "--limit", "1"); err == nil {
		t.Fatal("accepted filters on replay")
	}
	dest = "another"
	if _, err := run("migrate", "--manifest", path); err == nil {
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

type previewServer struct {
	rpc.UnimplementedReleaseMigrationServiceHandler
	repeatAsset bool
	calls       int
	upstreamID  string
}

func (s *previewServer) PreviewReleaseImport(_ context.Context, req *connect.Request[code.PreviewReleaseImportRequest]) (*connect.Response[code.PreviewReleaseImportResponse], error) {
	s.calls++
	r := req.Msg
	msg := &code.PreviewReleaseImportResponse{Upstream: "upstream/tool", GithubRepositoryId: s.upstreamID, HasMore: r.Page == 1}
	if r.RepositoryId != "repo-id" || r.Page < 1 || r.Page > 2 {
		return nil, fmt.Errorf("unexpected page")
	}
	if r.MetadataOnly {
		if r.ReleaseId != "6" || fmt.Sprint(r.AssetIds) != "[61]" {
			return nil, fmt.Errorf("wrong selection")
		}
		msg.Fingerprint = "verified-6"
		msg.TargetCommitOid = oid
		msg.Releases = []*code.PreviewReleaseImportResponse_PublishedRelease{{Id: "6", TagName: "v1.0.0", PublishedAt: "2026-01-01T00:00:00Z"}}
		r.Page = 2
		msg.HasMore = false
	}
	if r.ReleaseId == "6" {
		if r.Page == 1 || s.repeatAsset {
			msg.HasMore = true
			msg.Assets = []*code.PreviewReleaseImportResponse_Asset{{Id: "60", Name: "skip", Size: 12}}
		} else {
			msg.Assets = []*code.PreviewReleaseImportResponse_Asset{{Id: "61", Name: "tool", Size: 4294967296, Digest: "sha256:abc" + strings.Repeat("a", 61)}}
		}
	} else if r.ReleaseId != "" {
		return nil, fmt.Errorf("unexpected release")
	} else if r.Page == 1 {
		msg.Releases = []*code.PreviewReleaseImportResponse_PublishedRelease{
			{Id: "1", TagName: "v9.0.0", PublishedAt: "2025-01-01T00:00:00Z"},
			{Id: "2", TagName: "production", PublishedAt: "2026-01-01T00:00:00Z"},
			{Id: "4", TagName: "v3.0.0-beta.1", PublishedAt: "2026-05-01T00:00:00Z"},
			{Id: "5", TagName: "v4.0.0", PublishedAt: "2026-04-01T00:00:00Z", Prerelease: true},
		}
	} else {
		msg.Releases = []*code.PreviewReleaseImportResponse_PublishedRelease{
			{Id: "6", TagName: "v1.0.0", PublishedAt: "2026-01-01T00:00:00Z"},
			{Id: "7", TagName: "worker/v1.0.0", PublishedAt: "2024-01-01T00:00:00Z"},
			{Id: "8", TagName: "worker/v2.0", PublishedAt: "2024-02-01T00:00:00Z"},
		}
	}
	return connect.NewResponse(msg), nil
}

func TestPreviewEmptyPages(t *testing.T) {
	var progress previewProgress
	for range 2 {
		for range 9 {
			if err := progress.check(0, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := progress.check(1, true); err != nil {
			t.Fatal(err)
		}
	}
	for range 9 {
		if err := progress.check(0, true); err != nil {
			t.Fatal(err)
		}
	}
	if progress.check(0, true) == nil {
		t.Fatal("unbounded empty pages")
	}
}
