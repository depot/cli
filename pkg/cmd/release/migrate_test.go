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
		{"", "[6 2 1 8 7]", 0},
		{"--keep-latest=false --semver", "[6 1]", 6},
		{"--keep-latest", "[6 2 1 8 7]", 0},
		{"--keep-latest=false --semver --tag-prefix worker/v", "[7]", 7},
		{"--keep-latest=false --exclude-release 6 --limit 1", "[2]", 2},
		{"--include-prereleases --semver --limit 2", "[4 5]", 0},
		{"--keep-latest=false --since 2025-01-01 --before 2026-01-01", "[1]", 1},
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
	out, err := run("migrate", "--limit", "1", "--exclude-asset", "60", "--keep-latest=false", "--manifest", path, "-o", "json")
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
	if err != nil || !strings.Contains(human, "4294967296 bytes") || !strings.Contains(human, `Depot latest: "v1.0.0"`) {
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
func TestMigrateConfirmation(t *testing.T) {
	for answer, want := range map[string]bool{"yes\n": true, "Y\n": true, "no\n": false, "\n": false, "": false, "y": false, "maybe\n": false} {
		var prompt strings.Builder
		ok, err := confirmImport(strings.NewReader(answer), &prompt)
		if err != nil || ok != want || prompt.String() != "Import these releases? [y/N] " {
			t.Fatal(answer, ok, err, prompt.String())
		}
	}
}

func TestMigrateAutomaticPlan(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("AppData", home)
	var out, logs strings.Builder
	invoke := func(args ...string) error {
		out.Reset()
		logs.Reset()
		cmd := NewCmdRelease()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&out)
		cmd.SetErr(&logs)
		cmd.SetIn(strings.NewReader("yes\n"))
		cmd.SetArgs(append([]string{"migrate", "--org", "org"}, args...))
		return cmd.Execute()
	}
	for _, args := range [][]string{{"team/service", "--metadata-only"}, {"team/service", "--metadata-only", "--dry-run", "--yes"}, {"--repo", "team/service", "--metadata-only", "-o", "json"}} {
		if err := invoke(args...); err != nil || s.finds != 0 || s.reads != 0 || logs.Len() != 0 || out.Len() == 0 {
			t.Fatal(args, err, out.String(), logs.String())
		}
	}
	if err := invoke("team/service", "--tag-prefix", "missing", "--yes", "-o", "json"); err != nil || !json.Valid([]byte(out.String())) || !strings.Contains(out.String(), `"imported": 0`) || !strings.Contains(out.String(), `"skipped": 0`) || !strings.Contains(logs.String(), "0 releases") || s.finds != 0 || s.reads != 0 {
		t.Fatal(err, out.String(), logs.String())
	}
	var path string
	s.beforeFind = func() {
		log := logs.String()
		_, command, ok := strings.Cut(log, "Resume with depot release migrate --apply '")
		path, _, _ = strings.Cut(command, "' --org 'org'")
		if !ok || !strings.HasPrefix(path, home) || !strings.Contains(log, "1 releases, 0 assets, 0 bytes\nDepot latest: unchanged") || strings.Contains(log, "Import these releases?") {
			t.Errorf("missing preview or resume: %s", log)
			return
		}
		for _, file := range []string{path, path + ".run.json"} {
			data, err := os.ReadFile(file)
			if err != nil || !json.Valid(data) || strings.Contains(string(data), "secret") || !strings.Contains(string(data), "manifest_sha256") {
				t.Error("missing or unsafe state", file, err)
			}
		}
	}
	if err := invoke("team/service", "--repo", "team/service", "--metadata-only", "--yes", "-o", "json"); err != nil || !json.Valid([]byte(out.String())) || !strings.Contains(out.String(), `"imported": 1`) || strings.Contains(out.String()+logs.String(), "secret") || s.latest != 0 {
		t.Fatal(err, out.String(), logs.String())
	}
	s.beforeFind = nil
	if err := invoke("--apply", path, "-o", "json"); err != nil || !strings.Contains(out.String(), `"skipped": 1`) || s.finals != 1 || s.latest != 0 {
		t.Fatal(err, out.String())
	}
}

func TestMigratePlanFlags(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	path := filepath.Join(t.TempDir(), "saved plan.json")
	if out, err := execute("migrate", "team/service", "--org", "org", "--metadata-only", "--save-plan", path); err != nil || !strings.Contains(out, "Depot latest: unchanged") {
		t.Fatal(out, err)
	}
	for _, args := range [][]string{{"team/service", "--repo", "team/other"}, {"team/other", "--apply", path}, {"--repo", "team/other", "--apply", path}, {"--apply", path, "--manifest", path}, {"--apply", path, "--execute"}, {"--apply", path, "--save-plan", path}, {"--apply", path, "--keep-latest=false"}, {"--apply", path, "--limit", "1"}, {"--save-plan", path, "--yes"}, {"--execute"}} {
		if _, err := execute(append([]string{"migrate", "--org", "org"}, args...)...); err == nil {
			t.Fatal(args)
		}
	}
	if _, err := execute("migrate", "--apply", path, "--dry-run", "--yes"); err != nil || s.finds != 0 || s.reads != 0 {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := execute("migrate", "--apply", path); err != nil {
			t.Fatal(err)
		}
	}
	if s.finals != 1 || s.latest != 0 {
		t.Fatal("unexpected mutations")
	}
}

func TestMigrateLatestConflict(t *testing.T) {
	s, path := importFixture(t, 1, 0)
	s.latestConflict = true
	_, err := execute("migrate", "--org", "org", "--apply", path, "-o", "json")
	if err == nil || !strings.Contains(err.Error(), "1 imported, 0 already published") || !strings.Contains(err.Error(), "latest promotion failed: conflict") || !strings.Contains(err.Error(), "depot release migrate --apply '"+path+"' --org 'org'") || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}
