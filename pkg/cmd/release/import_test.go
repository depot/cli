package release

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	rpc "github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const oid = "0123456789012345678901234567890123456789"

type importServer struct {
	beforeFind     func()
	latestConflict bool
	upstreamID     string
	rpc.UnimplementedReleaseServiceHandler
	t *testing.T
	sync.Mutex
	barrier                                    chan struct{}
	order                                      []string
	published                                  map[string]bool
	attached                                   map[string]*code.ReleaseAsset
	transfers                                  map[string]int
	finds, finals, latest, active, peak, reads int
	failure                                    connect.Code
	wrongDate                                  bool
	currentLatest                              string
	deleted                                    string
	lose, corrupt                              bool
	cancel                                     context.CancelFunc
}

func (s *importServer) ListReleases(_ context.Context, req *connect.Request[code.ListReleasesRequest]) (*connect.Response[code.ListReleasesResponse], error) {
	s.Lock()
	s.reads++
	if s.barrier != nil && s.reads == 2 {
		close(s.barrier)
	}
	s.Unlock()
	if s.barrier != nil {
		select {
		case <-s.barrier:
		case <-time.After(5 * time.Second):
			s.t.Error("expected concurrent snapshot creation")
		}
	}
	s.Lock()
	defer s.Unlock()
	releases := []*code.Release{{RepositoryId: req.Msg.RepositoryId, Id: s.currentLatest, Latest: true}}
	for id, published := range s.published {
		if published {
			releases = append(releases, s.releaseFor(id, false))
		}
	}
	return connect.NewResponse(&code.ListReleasesResponse{Releases: releases}), nil
}

func (s *importServer) releaseFor(id string, draft bool) *code.Release {
	r := &code.Release{Id: "dest-" + id, RepositoryId: "repo", TagName: "v" + id, TargetCommitOid: oid, GithubSourceReleaseId: &id, Draft: draft, Prerelease: id == "25"}
	if !draft {
		n, _ := strconv.Atoi(id)
		if s.wrongDate {
			n++
		}
		r.PublishedAt = timestamppb.New(time.Date(2026, 1, 26-n, 0, 0, 0, 0, time.UTC))
	}
	return r
}

func (s *importServer) FindOrCreateReleaseDraft(_ context.Context, req *connect.Request[code.FindOrCreateReleaseDraftRequest]) (*connect.Response[code.FindOrCreateReleaseDraftResponse], error) {
	s.Lock()
	defer s.Unlock()
	if s.beforeFind != nil {
		s.beforeFind()
	}
	s.finds++
	if s.failure != 0 {
		return nil, connect.NewError(s.failure, errors.New("secret"))
	}
	src := req.Msg.Selection
	if src.GetReplaceDeletedReleaseId() != s.deleted {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("wrong deletion"))
	}
	if req.Msg.Source != nil || src == nil || src.Fingerprint != "verified-"+src.ReleaseId {
		return nil, fmt.Errorf("expected IDs and fingerprint only")
	}
	r := s.releaseFor(src.ReleaseId, !s.published[src.ReleaseId])
	res := &code.FindOrCreateReleaseDraftResponse{Release: r, Scope: &code.ReleaseImportScope{RepositoryId: req.Msg.RepositoryId, ReleaseId: r.Id, ScopeToken: "scope-secret"}}
	for _, id := range src.AssetIds {
		if file := s.attached[id]; file != nil {
			res.Assets = append(res.Assets, file)
		}
	}
	return connect.NewResponse(res), nil
}

func (s *importServer) ImportReleaseAsset(_ context.Context, req *connect.Request[code.ImportReleaseAssetRequest]) (*connect.Response[code.ImportReleaseAssetResponse], error) {
	s.Lock()
	s.active++
	s.peak = max(s.peak, s.active)
	s.Unlock()
	time.Sleep(10 * time.Millisecond)
	s.Lock()
	defer s.Unlock()
	s.active--
	id := req.Msg.GithubSourceAssetId
	s.transfers[id]++
	if req.Msg.Scope.ScopeToken != "scope-secret" {
		s.t.Error("missing scope")
	}
	a := s.attached[id]
	if a == nil {
		a = &code.ReleaseAsset{Id: "file-" + id, ReleaseId: req.Msg.Scope.ReleaseId, GithubSourceAssetId: &id, Name: "file" + id, Size: 42, Sha256: strings.Repeat("a", 64), UploadedAt: timestamppb.Now()}
		s.attached[id] = a
	}
	if s.lose {
		s.lose = false
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("lost secret"))
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.corrupt {
		a = proto.Clone(a).(*code.ReleaseAsset)
		a.Sha256 = "wrong"
	}
	return connect.NewResponse(&code.ImportReleaseAssetResponse{Asset: a}), nil
}

func (s *importServer) FinalizeReleaseImport(_ context.Context, req *connect.Request[code.FinalizeReleaseImportRequest]) (*connect.Response[code.FinalizeReleaseImportResponse], error) {
	s.Lock()
	defer s.Unlock()
	s.finals++
	id := strings.TrimPrefix(req.Msg.Scope.ReleaseId, "dest-")
	if req.Msg.Scope.ScopeToken != "scope-secret" {
		s.t.Error("premature or unscoped finalize")
	}
	s.order = append(s.order, id)
	s.published[id] = true
	release := s.releaseFor(id, false)
	return connect.NewResponse(&code.FinalizeReleaseImportResponse{Release: release}), nil
}
func (s *importServer) SetImportedReleaseLatest(_ context.Context, req *connect.Request[code.SetImportedReleaseLatestRequest]) (*connect.Response[code.SetImportedReleaseLatestResponse], error) {
	s.Lock()
	defer s.Unlock()
	s.latest++
	if s.latestConflict {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("secret"))
	}
	if req.Msg.GetExpectedLatestReleaseId() != "previous" || req.Msg.Scope.ReleaseId != "dest-1" || !s.published["1"] {
		s.t.Error("bad latest precondition")
	}
	r := s.releaseFor("1", false)
	r.Latest = true
	return connect.NewResponse(&code.SetImportedReleaseLatestResponse{Release: r}), nil
}

func (s *importServer) PreviewReleaseImport(_ context.Context, req *connect.Request[code.PreviewReleaseImportRequest]) (*connect.Response[code.PreviewReleaseImportResponse], error) {
	id := req.Msg.ReleaseId
	if id == "" {
		id = "1"
	}
	n, _ := strconv.Atoi(id)
	var files []*code.PreviewReleaseImportResponse_Asset
	for _, asset := range req.Msg.AssetIds {
		files = append(files, &code.PreviewReleaseImportResponse_Asset{Id: asset, Name: "file" + asset, Size: 42, Digest: "sha256:" + strings.Repeat("a", 64)})
	}
	var deleted *string
	if s.deleted != "" && req.Msg.MetadataOnly {
		deleted = &s.deleted
	}
	return connect.NewResponse(&code.PreviewReleaseImportResponse{DeletedReleaseId: deleted, Fingerprint: "verified-" + id, Assets: files,
		Upstream: "upstream/tool", GithubRepositoryId: s.upstreamID, Title: "title", Notes: "notes", TargetCommitOid: oid,
		Releases: []*code.PreviewReleaseImportResponse_PublishedRelease{{Id: id, TagName: "v" + id, PublishedAt: fmt.Sprintf("2026-01-%02dT00:00:00Z", 26-n), Prerelease: id == "25"}},
	}), nil
}

func importFixture(t *testing.T, n, files int) (*importServer, string) {
	t.Helper()
	t.Setenv("DEPOT_API_URL", "https://depot.test")
	t.Setenv("DEPOT_TOKEN", "depot-secret")
	t.Setenv("GH_TOKEN", "github-secret")
	s := &importServer{t: t, upstreamID: "99", currentLatest: "previous", published: map[string]bool{}, attached: map[string]*code.ReleaseAsset{}, transfers: map[string]int{}}
	mux := http.NewServeMux()
	mux.Handle(rpc.NewReleaseMigrationServiceHandler(s))
	mux.Handle(rpc.NewReleaseServiceHandler(s))
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Host {
		case "depot.test":
			if r.Header.Get("Authorization") != "Bearer depot-secret" {
				t.Error("wrong Depot credentials")
			}
			if r.URL.Path == "/api/v3/repos/team/service" && r.Method == "GET" {
				fmt.Fprint(w, `{"node_id":"repo"}`)
			} else if r.URL.Path == "/api/v3/repos/team/other" {
				fmt.Fprint(w, `{"node_id":"other"}`)
			} else {
				if (r.Header.Get("X-Depot-Org") != "org" && r.URL.Path != rpc.ReleaseMigrationServicePreviewReleaseImportProcedure) || (!strings.Contains(r.URL.Path, ".ReleaseMigrationService/") && r.URL.Path != rpc.ReleaseServiceListReleasesProcedure) {
					t.Errorf("unexpected RPC %s", r.URL)
				}
				mux.ServeHTTP(w, r)
			}
		default:
			t.Error("unexpected host")
		}
		return w.Result(), nil
	})
	m := migration{Version: 1, Source: "upstream/tool", Destination: "repo", Latest: 1}
	for j := 1; j <= n; j++ {
		r := selectedRelease{githubRelease: githubRelease{ID: int64(j), Tag: fmt.Sprintf("v%d", j), Published: time.Date(2026, 1, 26-j, 0, 0, 0, 0, time.UTC), Prerelease: j == 25}, Assets: []githubAsset{}}
		if j == 1 {
			for k := 1; k <= files; k++ {
				r.Assets = append(r.Assets, githubAsset{ID: int64(k), Name: fmt.Sprintf("file%d", k), Size: 42, State: "uploaded", Digest: "sha256:" + strings.Repeat("a", 64)})
			}
		}
		m.Releases = append(m.Releases, r)
	}
	path := filepath.Join(t.TempDir(), "manifest")
	if err := m.save(path); err != nil {
		t.Fatal(err)
	}
	return s, path
}

func executeImport(ctx context.Context, path string) (string, error) {
	cmd := NewCmdRelease()
	cmd.SetArgs([]string{"migrate", "--repo", "team/service", "--org", "org", "--manifest", path, "--execute", "-o", "json"})
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func TestMigrateResume(t *testing.T) {
	s, path := importFixture(t, 25, 17)
	before, _ := os.ReadFile(path)
	s.lose = true
	out, err := executeImport(t.Context(), path)
	if err == nil || !strings.Contains(err.Error(), "24 of 25") || !strings.Contains(out, `[25/25] Importing "v1"`) || strings.Contains(out+err.Error(), "secret") || s.finals != 24 || s.latest != 0 || len(s.attached) == 0 || len(s.attached) >= 17 {
		t.Fatal(out, err)
	}
	snapshot, err := os.ReadFile(path + ".run.json")
	if err != nil {
		t.Fatal(err)
	}
	out, err = executeImport(t.Context(), path)
	if err != nil || s.finds != 50 || s.finals != 25 || s.latest != 1 || s.reads != 1 || s.peak != 5 || len(s.attached) != 17 || !strings.Contains(out, `"skipped": 24`) {
		t.Fatal(out, err, s.peak)
	}
	for n, id := range s.order {
		if id != fmt.Sprint(25-n) {
			t.Fatalf("incorrect publication order %v", s.order)
		}
	}
	for id, count := range s.transfers {
		if count != 1 {
			t.Errorf("asset %s transferred %d times", id, count)
		}
	}
	for file, want := range map[string][]byte{path: before, path + ".run.json": snapshot} {
		data, err := os.ReadFile(file)
		if err != nil || string(data) != string(want) || strings.Contains(string(data)+out, "secret") {
			t.Fatal("changed snapshot or exposed credentials")
		}
	}
}

func TestMigrateStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		code connect.Code
		want string
	}{
		{"rate limit", connect.CodeResourceExhausted, "GitHub rate limits"},
		{"competing", connect.CodeAborted, "concurrent"},
		{"unsupported", connect.CodeUnimplemented, "does not support"}, {"tag", connect.CodeAlreadyExists, "conflict"}, {"edited", connect.CodeFailedPrecondition, "conflict"}, {"corrupt", 0, "verification"}, {"cancel", 0, "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path := importFixture(t, 1, 1)
			s.failure = tc.code
			s.corrupt = tc.name == "corrupt"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "cancel" {
				s.cancel = cancel
			}
			out, err := executeImport(ctx, path)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(out, "secret") || s.latest != 0 || s.finals != 0 {
				t.Fatal(out, err)
			}
		})
	}
}

func TestMigrateMetadataOnly(t *testing.T) {
	s, path := importFixture(t, 1, 0)
	if out, err := executeImport(t.Context(), path); err != nil || len(s.transfers) != 0 || s.finals != 1 || s.latest != 1 {
		t.Fatal(out, err)
	}
}

func TestMigrateConcurrent(t *testing.T) {
	s, path := importFixture(t, 1, 1)
	// Both runs must observe a missing snapshot before either can publish.
	s.barrier = make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if out, err := executeImport(t.Context(), path); err != nil {
				t.Error(out, err)
			}
		})
	}
	wg.Wait()
	if len(s.attached) != 1 || len(s.published) != 1 || !s.published["1"] || s.latest != 2 {
		t.Fatal("imports did not converge")
	}
}

// Opt in only with a reviewed selection for a disposable destination. This
// publishes real releases and can change that repository's latest pointer.
func TestMigrateDeployed(t *testing.T) {
	path := os.Getenv("DEPOT_RELEASE_IMPORT_E2E_MANIFEST")
	repo := os.Getenv("DEPOT_RELEASE_IMPORT_E2E_REPO")
	if path == "" || repo == "" || os.Getenv("DEPOT_API_URL") == "" {
		t.Skip("requires explicit import manifest, destination and API endpoint")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m migration
	if json.Unmarshal(data, &m) != nil || len(m.Releases) == 0 {
		t.Fatal("expected a nonempty manifest")
	}
	for attempt := range 2 {
		out, err := execute("migrate", "--repo", repo, "--manifest", path, "--execute", "-o", "json")
		if err != nil {
			t.Fatal(err)
		}
		var result struct{ Imported, Skipped int }
		if json.Unmarshal([]byte(out), &result) != nil || result.Imported+result.Skipped != len(m.Releases) || (attempt == 1 && result.Skipped != len(m.Releases)) {
			t.Fatalf("unexpected result %s", out)
		}
	}
}

func TestMigrateKeepLatest(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	path := filepath.Join(t.TempDir(), "backfill")
	out, err := run("migrate", "--manifest", path, "--metadata-only", "--keep-latest")
	if err != nil || !strings.Contains(out, "Depot latest: unchanged") {
		t.Fatal(out, err)
	}
	for range 2 {
		if out, err := executeImport(t.Context(), path); err != nil {
			t.Fatal(out, err)
		}
	}
	if s.finals != 1 || s.reads != 1 || s.latest != 0 {
		t.Fatal("backfill should capture prior publications once and leave latest unchanged")
	}
}

func TestMigrateResumeRejectsReplacedMirror(t *testing.T) {
	s, path := importFixture(t, 1, 0)
	if _, err := executeImport(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	s.upstreamID = "100"
	if _, err := executeImport(t.Context(), path); err == nil || !strings.Contains(err.Error(), "mirror") || s.finds != 1 || s.latest != 1 {
		t.Fatalf("expected resume to stop before writes: %v", err)
	}
}

func TestMigrateEmptyLegacySelection(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	path := filepath.Join(t.TempDir(), "empty")
	m := migration{Version: 1, Source: "upstream/tool", Destination: "repo", Releases: []selectedRelease{}}
	if err := m.save(path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if out, err := executeImport(t.Context(), path); err != nil || !strings.Contains(out, `"imported": 0`) {
			t.Fatal(out, err)
		}
	}
	if _, err := os.Stat(path + ".run.json"); !os.IsNotExist(err) || s.finds != 0 || s.latest != 0 {
		t.Fatal("empty import wrote state")
	}
}

func TestFrozenManifestRejectsEdits(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	path := filepath.Join(t.TempDir(), "frozen")
	if _, err := run("migrate", "--org", "org", "--manifest", path, "--metadata-only", "--keep-latest=false"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m migration
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	m.Latest = 0
	if err := m.save(path + ".edited"); err != nil {
		t.Fatal(err)
	}
	if _, err := executeImport(t.Context(), path+".edited"); err == nil || !strings.Contains(err.Error(), "manifest changed") || s.finds != 0 {
		t.Fatal("accepted edited manifest", err)
	}
}

func TestFrozenManifest(t *testing.T) {
	s, _ := importFixture(t, 1, 0)
	s.currentLatest = "at-preview"
	path := filepath.Join(t.TempDir(), "frozen")
	if _, err := run("migrate", "--org", "org", "--manifest", path, "--metadata-only", "--keep-latest=false"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "verified-1") || strings.Contains(string(data), "notes") || strings.Contains(string(data), "title") {
		t.Fatal(string(data), err)
	}
	if s.reads != 0 {
		t.Fatal("preview captured destination state")
	}
	for _, latest := range []string{"previous", "changed-after-execution"} {
		s.currentLatest = latest
		if out, err := executeImport(t.Context(), path); err != nil {
			t.Fatal(out, err)
		}
	}
	if _, err := os.Stat(path + ".import.json"); !os.IsNotExist(err) || s.reads != 1 || s.finals != 1 || s.latest != 2 {
		t.Fatal("expected the first execution's latest precondition on both attempts")
	}
}

func TestMigrateLegacyPublicationTime(t *testing.T) {
	s, path := importFixture(t, 1, 0)
	s.published["1"] = true
	s.wrongDate = true
	s.currentLatest = "changed-since-legacy-run"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	latest := "previous"
	if err := saveSelection(path+".import.json", importSnapshot{
		ManifestHash: fmt.Sprintf("%x", sha256.Sum256(data)), Repository: 99, Latest: &latest,
		Metadata: map[int64]releaseMetadata{1: {Commit: oid, Title: "title", Notes: "notes"}},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if out, err := executeImport(t.Context(), path); err != nil || !strings.Contains(out, `"skipped": 1`) {
			t.Fatal(out, err)
		}
	}
	if s.finals != 0 || s.latest != 2 || s.reads != 1 {
		t.Fatal("expected to skip the existing publication on both attempts")
	}
}

func TestReimportDeleted(t *testing.T) {
	s, legacy := importFixture(t, 1, 0)
	path := filepath.Join(t.TempDir(), "replacement")
	preview := []string{"migrate", "--manifest", path, "--metadata-only", "--keep-latest=false"}
	replace := append(preview, "--reimport-deleted")
	if _, err := run(replace...); err == nil || !strings.Contains(err.Error(), "no deleted imports") {
		t.Fatal(err)
	}
	s.deleted = "rel_old"
	if _, err := executeImport(t.Context(), legacy); err == nil || !strings.Contains(err.Error(), "--reimport-deleted") {
		t.Fatal(err)
	}
	if _, err := run(preview...); err == nil || !strings.Contains(err.Error(), "--reimport-deleted") {
		t.Fatal(err)
	}
	if out, err := run(replace...); err != nil || !strings.Contains(out, "rel_old") {
		t.Fatal(out, err)
	}
	if _, err := run(replace...); err == nil || !strings.Contains(err.Error(), "existing manifest") || s.finds != 0 {
		t.Fatal(err)
	}
	for range 2 {
		if out, err := executeImport(t.Context(), path); err != nil {
			t.Fatal(out, err)
		}
	}
	s.deleted = "rel_new"
	if _, err := executeImport(t.Context(), path); err == nil || s.finals != 1 || s.latest != 2 {
		t.Fatal("stale manifest adopted a second deletion", err)
	}
}

func TestMigrateWrongPublicationTime(t *testing.T) {
	s, path := importFixture(t, 1, 0)
	s.wrongDate = true
	for attempt := range 2 {
		if _, err := executeImport(t.Context(), path); err == nil || !strings.Contains(err.Error(), "publication time differs") {
			t.Fatalf("attempt %d accepted incorrect date: %v", attempt+1, err)
		}
		if s.finals != 1 || s.latest != 0 {
			t.Fatalf("attempt %d: finalized %d times, promoted %d times", attempt+1, s.finals, s.latest)
		}
	}
}
