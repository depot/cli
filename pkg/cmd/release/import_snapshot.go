package release

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

// New manifests embed the server fingerprints. Version 1 used a separate
// snapshot and sometimes stored full titles and notes instead.
type importSnapshot struct {
	ManifestHash string                    `json:"manifest_sha256,omitempty"`
	Repository   int64                     `json:"github_repository_id"`
	Latest       *string                   `json:"expected_latest_release_id"`
	Metadata     map[int64]releaseMetadata `json:"metadata"`
}
type releaseMetadata struct {
	Fingerprint string `json:"fingerprint,omitempty"`
	Title       string `json:"name,omitempty"`
	Notes       string `json:"body,omitempty"`
	Commit      string `json:"commit"`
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
		if m.Snapshot == nil || m.Repository <= 0 || m.Snapshot.Repository != m.Repository || (m.Latest != 0 && m.Snapshot.Latest == nil) {
			return importSnapshot{}, fmt.Errorf("invalid frozen manifest")
		}
		hash, err := m.manifestHash()
		if err != nil || hash != m.Snapshot.ManifestHash {
			return importSnapshot{}, fmt.Errorf("frozen manifest changed, save a new preview")
		}
		return *m.Snapshot, nil
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	load := func() (importSnapshot, error) {
		var s importSnapshot
		saved, err := os.ReadFile(path)
		if err != nil {
			return s, err
		}
		if json.Unmarshal(saved, &s) != nil || s.ManifestHash != hash || s.Repository <= 0 || (m.Latest != 0 && s.Latest == nil) {
			return s, fmt.Errorf("invalid or mismatched import snapshot %q", path)
		}
		if m.Repository != 0 && m.Repository != s.Repository {
			return s, fmt.Errorf("snapshot repository mismatch")
		}
		m.Repository = s.Repository
		return o.freeze(ctx, &m, &s)
	}
	s, err := load()
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	// An empty selection has no inputs to freeze. Check mirror access without
	// persisting a snapshot that a legacy manifest cannot populate.
	if len(m.Releases) == 0 {
		_, err = m.page(ctx, o, "", 1, false)
		return s, err
	}
	s, err = o.freeze(ctx, &m, nil)
	if err != nil {
		return s, err
	}
	s.ManifestHash = hash
	err = saveSelection(path, s)
	if errors.Is(err, os.ErrExist) {
		return load()
	}
	return s, err
}

func (r selectedRelease) assetIDs() []string {
	ids := make([]string, len(r.Assets))
	for i, a := range r.Assets {
		ids[i] = strconv.FormatInt(a.ID, 10)
	}
	return ids
}

func (o *options) freeze(ctx context.Context, m *migration, previous *importSnapshot) (importSnapshot, error) {
	s := importSnapshot{Metadata: make(map[int64]releaseMetadata)}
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
		if previous != nil {
			old := previous.Metadata[r.ID]
			if old.Commit != meta.Commit || (old.Fingerprint != "" && old.Fingerprint != meta.Fingerprint) || (old.Fingerprint == "" && (old.Title != msg.Title || old.Notes != msg.Notes)) {
				return s, fmt.Errorf("GitHub release %d changed since snapshot", r.ID)
			}
		}
		s.Metadata[r.ID] = meta
	}
	s.Repository = m.Repository
	if previous != nil {
		s.Latest = previous.Latest
	} else if m.Latest != 0 {
		latest, err := o.currentLatest(ctx, m.Destination)
		if err != nil {
			return s, err
		}
		s.Latest = &latest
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

func (o *options) currentLatest(ctx context.Context, repo string) (string, error) {
	client := api.NewReleaseClient()
	request := &code.ListReleasesRequest{RepositoryId: repo, PageSize: 100}
	for {
		page, err := client.ListReleases(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(request), o.token, o.org))
		if err != nil {
			return "", migrationError(err)
		}
		for _, r := range page.Msg.Releases {
			if r.Latest {
				if r.Id == "" || r.RepositoryId != repo || r.Draft || r.Prerelease {
					return "", fmt.Errorf("invalid latest release")
				}
				return r.Id, nil
			}
		}
		if page.Msg.NextPageToken == "" {
			return "", nil
		}
		if page.Msg.NextPageToken == request.PageToken {
			return "", fmt.Errorf("invalid release page token")
		}
		request.PageToken = page.Msg.NextPageToken
	}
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
