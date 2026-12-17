package release

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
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
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	s.ManifestHash = hash
	token := githubToken()
	var repo struct{ ID int64 }
	if _, err := githubMetadata(ctx, "https://api.github.com/repos/"+m.Source, token, &repo); err != nil {
		return s, err
	}
	if repo.ID <= 0 {
		return s, fmt.Errorf("missing GitHub repository ID")
	}
	s.Repository = repo.ID
	base := fmt.Sprintf("https://api.github.com/repositories/%d", repo.ID)
	s.Metadata = make(map[int64]releaseMetadata)
	for _, r := range m.Releases {
		var release struct {
			githubRelease
			Name string
			Body string
		}
		if _, err := githubMetadata(ctx, fmt.Sprintf("%s/releases/%d", base, r.ID), token, &release); err != nil {
			return s, err
		}
		if release.ID != r.ID || release.Tag != r.Tag || release.Draft || release.Prerelease != r.Prerelease || !release.Published.Equal(r.Published) {
			return s, fmt.Errorf("GitHub release %d changed since preview", r.ID)
		}
		commit, err := resolveGitHubTag(ctx, base, r.Tag, token)
		if err != nil {
			return s, err
		}
		s.Metadata[r.ID] = releaseMetadata{release.Name, release.Body, commit}
	}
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

// Follow annotated tags just as the migration service does. A release's
// target_commitish can be a moving branch and is not the tag's pinned commit.
func resolveGitHubTag(ctx context.Context, base, tag, token string) (string, error) {
	parts := strings.Split(tag, "/")
	for n, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", fmt.Errorf("invalid tag %q", tag)
		}
		parts[n] = url.PathEscape(p)
	}
	path := base + "/git/ref/tags/" + strings.Join(parts, "/")
	for depth := 0; depth <= 8; depth++ {
		var ref struct{ Object struct{ Type, SHA string } }
		if _, err := githubMetadata(ctx, path, token, &ref); err != nil {
			return "", err
		}
		if !commitOID.MatchString(ref.Object.SHA) {
			break
		}
		switch ref.Object.Type {
		case "commit":
			return ref.Object.SHA, nil
		case "tag":
			path = base + "/git/tags/" + ref.Object.SHA
		default:
			return "", fmt.Errorf("tag %q does not point to a commit", tag)
		}
	}
	return "", fmt.Errorf("cannot resolve GitHub tag %q", tag)
}
