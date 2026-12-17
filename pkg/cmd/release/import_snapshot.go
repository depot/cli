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
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

// The preview fixes membership. Freeze the extra RPC inputs before the first
// mutation so a rerun cannot adopt a changed tag, release or latest pointer.
type importSnapshot struct {
	ManifestHash string                    `json:"manifest_sha256"`
	Repository   int64                     `json:"github_repository_id"`
	Latest       *string                   `json:"expected_latest_release_id"`
	Metadata     map[int64]releaseMetadata `json:"metadata"`
}
type releaseMetadata struct {
	Title  string `json:"name"`
	Notes  string `json:"body"`
	Commit string `json:"commit"`
}

func (o *options) snapshot(ctx context.Context, m migration, path string, data []byte) (importSnapshot, error) {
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
		return s, nil
	}
	s, err := load()
	if err == nil {
		if m.Repository != 0 && m.Repository != s.Repository {
			return s, fmt.Errorf("snapshot repository mismatch")
		}
		m.Repository = s.Repository
		// Require a mirror-aware server even when resuming an old snapshot.
		_, err = m.page(ctx, o, "", 1, false)
		return s, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	// An empty selection has no inputs to freeze. Check mirror access without
	// persisting a snapshot that a legacy manifest cannot populate.
	if len(m.Releases) == 0 {
		_, err = m.page(ctx, o, "", 1, false)
		return s, err
	}
	s.ManifestHash = hash
	s.Metadata = make(map[int64]releaseMetadata)
	for _, r := range m.Releases {
		msg, err := m.page(ctx, o, strconv.FormatInt(r.ID, 10), 1, true)
		if err != nil {
			return s, err
		}
		if len(msg.Releases) != 1 {
			return s, fmt.Errorf("missing release %d in mirror", r.ID)
		}
		release, err := parseRelease(msg.Releases[0])
		if err != nil || release.ID != r.ID || release.Tag != r.Tag || release.Prerelease != r.Prerelease || !release.Published.Equal(r.Published) || !commitOID.MatchString(msg.TargetCommitOid) {
			return s, fmt.Errorf("GitHub release %d changed since preview", r.ID)
		}
		s.Metadata[r.ID] = releaseMetadata{msg.Title, msg.Notes, msg.TargetCommitOid}
	}
	s.Repository = m.Repository
	if m.Latest != 0 {
		latest, err := o.currentLatest(ctx, m.Destination)
		if err != nil {
			return s, err
		}
		s.Latest = &latest
	}
	err = saveSelection(path, s)
	if errors.Is(err, os.ErrExist) {
		// Another process published first. Use its frozen inputs, including latest.
		return load()
	}
	return s, err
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

func (s importSnapshot) source(r selectedRelease) *code.GitHubReleaseSource {
	meta := s.Metadata[r.ID]
	src := &code.GitHubReleaseSource{RepositoryId: strconv.FormatInt(s.Repository, 10), ReleaseId: strconv.FormatInt(r.ID, 10), TagName: r.Tag, TargetCommitOid: meta.Commit, Title: meta.Title, Notes: meta.Notes, Prerelease: r.Prerelease, Selection: &code.GitHubReleaseSource_Selection{}}
	for _, a := range r.Assets {
		src.Selection.Assets = append(src.Selection.Assets, &code.GitHubReleaseSource_Asset{AssetId: strconv.FormatInt(a.ID, 10), Name: a.Name, Size: uint64(a.Size), Sha256: strings.TrimPrefix(a.Digest, "sha256:")})
	}
	return src
}
