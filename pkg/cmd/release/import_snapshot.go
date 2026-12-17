package release

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

// New manifests embed the server fingerprints. Version 1 used a separate
// snapshot and sometimes stored full titles and notes instead.
type importSnapshot struct {
	ManifestHash string                    `json:"manifest_sha256,omitempty"`
	Repository   int64                     `json:"github_repository_id"`
	Latest       *string                   `json:"expected_latest_release_id,omitempty"`
	Metadata     map[int64]releaseMetadata `json:"metadata"`
}

type priorPublication struct {
	ID        string    `json:"id"`
	Published time.Time `json:"published_at"`
}

// Only publications observed before the first write can retain a legacy date.
type importRun struct {
	ManifestHash string                     `json:"manifest_sha256"`
	Latest       *string                    `json:"expected_latest_release_id,omitempty"`
	Existing     map[int64]priorPublication `json:"existing,omitempty"`
	Legacy       *importSnapshot            `json:"legacy_snapshot,omitempty"`
}

type releaseMetadata struct {
	ReplaceDeleted string `json:"replace_deleted_release_id,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
	Title          string `json:"name,omitempty"`
	Notes          string `json:"body,omitempty"`
	Commit         string `json:"commit"`
}

// Detect local edits, including a changed latest selection, before any writes.
// The API separately verifies the upstream fingerprints on every mutation.
func (m migration) manifestHash() (string, error) {
	snapshot := *m.Snapshot
	snapshot.ManifestHash = ""
	m.Snapshot = &snapshot
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (o *options) snapshot(ctx context.Context, m migration, path string, data []byte) (importSnapshot, error) {
	if m.Version == 2 {
		if m.Snapshot == nil || m.Repository <= 0 || m.Snapshot.Repository != m.Repository {
			return importSnapshot{}, fmt.Errorf("invalid frozen manifest")
		}
		hash, err := m.manifestHash()
		if err != nil || hash != m.Snapshot.ManifestHash {
			return importSnapshot{}, fmt.Errorf("frozen manifest changed, save a new preview")
		}
		return *m.Snapshot, nil
	}
	if len(m.Releases) == 0 {
		_, err := m.page(ctx, o, "", 1, false)
		return importSnapshot{}, err
	}
	var previous *importSnapshot
	saved, err := os.ReadFile(path + ".import.json")
	if err == nil {
		if json.Unmarshal(saved, &previous) != nil || previous == nil || previous.ManifestHash != fmt.Sprintf("%x", sha256.Sum256(data)) || previous.Repository <= 0 || (m.Latest != 0 && previous.Latest == nil) || (m.Repository != 0 && m.Repository != previous.Repository) {
			return importSnapshot{}, fmt.Errorf("invalid or mismatched legacy import snapshot")
		}
		m.Repository = previous.Repository
	} else if !errors.Is(err, os.ErrNotExist) {
		return importSnapshot{}, err
	}
	return o.freeze(ctx, &m, previous, false)
}

// Capture destination state at execution, never while saving a preview.
// Concurrent first executions must use the same winner before either writes.
func (o *options) startRun(ctx context.Context, m migration, s importSnapshot, path string, data []byte) (importRun, error) {
	if len(m.Releases) == 0 {
		return importRun{}, nil
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	load := func() (importRun, error) {
		var run importRun
		saved, err := os.ReadFile(path)
		if err != nil {
			return run, err
		}
		if json.Unmarshal(saved, &run) != nil || run.ManifestHash != hash || (m.Latest != 0 && run.Latest == nil) {
			return run, fmt.Errorf("invalid or mismatched import run %q", path)
		}
		if m.Version == 1 && (run.Legacy == nil || run.Legacy.Repository != s.Repository || !maps.Equal(run.Legacy.Metadata, s.Metadata)) {
			return run, fmt.Errorf("GitHub mirror or release changed since first execution")
		}
		return run, nil
	}
	run, err := load()
	if !errors.Is(err, os.ErrNotExist) {
		return run, err
	}
	run.ManifestHash = hash
	if m.Version == 1 {
		run.Legacy = &s
		run.Latest = s.Latest
	}
	if err := o.captureDestination(ctx, m, &run); err != nil {
		return run, err
	}
	err = saveSelection(path, run)
	if errors.Is(err, os.ErrExist) {
		return load()
	}
	return run, err
}

func (r selectedRelease) assetIDs() []string {
	ids := make([]string, len(r.Assets))
	for i, a := range r.Assets {
		ids[i] = strconv.FormatInt(a.ID, 10)
	}
	return ids
}

func (o *options) freeze(ctx context.Context, m *migration, previous *importSnapshot, reimport bool) (importSnapshot, error) {
	s := importSnapshot{Metadata: make(map[int64]releaseMetadata)}
	hasReplacement := false
	for _, r := range m.Releases {
		msg, err := m.page(ctx, o, strconv.FormatInt(r.ID, 10), 1, true, r.assetIDs()...)
		if err != nil {
			return s, err
		}
		if msg.Fingerprint == "" {
			return s, fmt.Errorf("server does not support verified release selections")
		}
		if len(msg.Releases) != 1 {
			return s, fmt.Errorf("missing release %d in mirror", r.ID)
		}
		release, err := parseRelease(msg.Releases[0])
		if err != nil || release.ID != r.ID || release.Tag != r.Tag || release.Prerelease != r.Prerelease || !release.Published.Equal(r.Published) || !commitOID.MatchString(msg.TargetCommitOid) || !r.matchesAssets(msg.Assets) {
			return s, fmt.Errorf("GitHub release %d changed since preview", r.ID)
		}
		meta := releaseMetadata{Commit: msg.TargetCommitOid, Fingerprint: msg.Fingerprint}
		if deleted := msg.GetDeletedReleaseId(); deleted != "" {
			if !reimport {
				return s, fmt.Errorf("Depot release %q for %q was deleted. Exclude GitHub release %d or save a new manifest with --reimport-deleted", deleted, r.Tag, r.ID)
			}
			meta.ReplaceDeleted = deleted
			hasReplacement = true
		}
		if previous != nil {
			old := previous.Metadata[r.ID]
			if old.Commit != meta.Commit || (old.Fingerprint != "" && old.Fingerprint != meta.Fingerprint) || (old.Fingerprint == "" && (old.Title != msg.Title || old.Notes != msg.Notes)) {
				return s, fmt.Errorf("GitHub release %d changed since snapshot", r.ID)
			}
		}
		s.Metadata[r.ID] = meta
	}
	if reimport && !hasReplacement {
		return s, fmt.Errorf("server reported no deleted imports in this selection")
	}
	s.Repository = m.Repository
	if previous != nil {
		s.Latest = previous.Latest
	}
	return s, nil
}

func (r selectedRelease) matchesAssets(files []*code.PreviewReleaseImportResponse_Asset) bool {
	if len(files) != len(r.Assets) {
		return false
	}
	expected := make(map[string]githubAsset, len(r.Assets))
	for _, a := range r.Assets {
		expected[strconv.FormatInt(a.ID, 10)] = a
	}
	for _, f := range files {
		a, ok := expected[f.GetId()]
		if !ok || a.Name != f.Name || uint64(a.Size) != f.Size || a.Digest != f.Digest {
			return false
		}
		delete(expected, f.Id)
	}
	return true
}

func (o *options) captureDestination(ctx context.Context, m migration, run *importRun) error {
	selected := make(map[string]selectedRelease, len(m.Releases))
	for _, r := range m.Releases {
		selected[strconv.FormatInt(r.ID, 10)] = r
	}
	run.Existing = make(map[int64]priorPublication)
	client := api.NewReleaseClient()
	request := &code.ListReleasesRequest{RepositoryId: m.Destination, PageSize: 100}
	var latest string
	for {
		page, err := client.ListReleases(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(request), o.token, o.org))
		if err != nil {
			return migrationError(err)
		}
		for _, r := range page.Msg.Releases {
			if r.Id == "" || r.RepositoryId != m.Destination {
				return fmt.Errorf("invalid destination release")
			}
			if r.Latest {
				if r.Draft || r.Prerelease || latest != "" {
					return fmt.Errorf("invalid latest release")
				}
				latest = r.Id
			}
			if src, ok := selected[r.GetGithubSourceReleaseId()]; ok && !r.Draft && r.PublishedAt.IsValid() && !r.PublishedAt.AsTime().Equal(src.Published) {
				run.Existing[src.ID] = priorPublication{ID: r.Id, Published: r.PublishedAt.AsTime()}
			}
		}
		if page.Msg.NextPageToken == "" {
			break
		}
		if page.Msg.NextPageToken == request.PageToken {
			return fmt.Errorf("invalid release page token")
		}
		request.PageToken = page.Msg.NextPageToken
	}
	if m.Latest != 0 && run.Latest == nil {
		run.Latest = &latest
	}
	return nil
}

var commitOID = regexp.MustCompile("^[0-9a-f]{40}$")
var assetDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

func (m migration) validate() error {
	seen := map[int64]bool{}
	assets := map[int64]bool{}
	for _, r := range m.Releases {
		if seen[r.ID] || r.ID <= 0 || r.Draft || r.Tag == "" || r.Published.IsZero() || r.Assets == nil || (r.ID == m.Latest && r.Prerelease) {
			return fmt.Errorf("invalid selected release %d", r.ID)
		}
		seen[r.ID] = true
		for _, a := range r.Assets {
			if assets[a.ID] || a.ID <= 0 || a.State != "uploaded" || a.Name == "" || a.Size < 0 || (a.Digest != "" && !assetDigest.MatchString(a.Digest)) {
				return fmt.Errorf("invalid selected asset %d", a.ID)
			}
			assets[a.ID] = true
		}
	}
	if m.Latest != 0 && !seen[m.Latest] {
		return fmt.Errorf("latest release is outside selection")
	}
	return nil
}
