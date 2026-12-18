package release

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"golang.org/x/mod/semver"
)

type migration struct {
	Organization string            `json:"depot_organization_id,omitempty"`
	Snapshot     *importSnapshot   `json:"snapshot,omitempty"`
	Repository   int64             `json:"github_repository_id,omitempty"`
	Version      int               `json:"version"`
	Source       string            `json:"github_repository"`
	Destination  string            `json:"depot_repository_id"`
	Releases     []selectedRelease `json:"releases"`
	Latest       int64             `json:"latest_release_id,omitempty"`
}

type githubRelease struct {
	ID         int64     `json:"id"`
	Tag        string    `json:"tag_name"`
	Published  time.Time `json:"published_at"`
	Draft      bool      `json:"draft,omitempty"`
	Prerelease bool      `json:"prerelease"`
}

// Ignore embedded assets. Only the dedicated paginated endpoint is authoritative.
type selectedRelease struct {
	githubRelease
	Assets []githubAsset `json:"assets"`
}

type githubAsset struct {
	State       string `json:"state"`
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

type selection struct {
	limit                                int
	prefix                               string
	includePre, semverOnly, metadataOnly bool
	since, before                        time.Time
	skipReleases, skipAssets             []int64
}

// Recognize version suffixes even on component tags and shortened versions.
// A date-like tag such as production-2026-12-17 has no dotted version.
var prereleaseTag = regexp.MustCompile(`(^|[/_-])v?[0-9]+\.[0-9]+(\.[0-9]+)?-[0-9A-Za-z.-]+(\+[0-9A-Za-z.-]+)?$`)

func (s selection) stable(r githubRelease) bool {
	tag := strings.TrimPrefix(r.Tag, s.prefix)
	return !r.Prerelease && !prereleaseTag.MatchString(tag)
}

func (s selection) matches(r githubRelease) bool {
	if r.Draft || r.Published.IsZero() || r.Published.Before(s.since) || (!s.before.IsZero() && !r.Published.Before(s.before)) || slices.Contains(s.skipReleases, r.ID) {
		return false
	}
	tag, ok := strings.CutPrefix(r.Tag, s.prefix)
	if !ok || (!s.includePre && !s.stable(r)) {
		return false
	}
	if !s.semverOnly {
		return true
	}
	// x/mod also accepts shortened versions such as v1 and v1.2.
	v := "v" + strings.TrimPrefix(tag, "v")
	core, _, _ := strings.Cut(v, "-")
	core, _, _ = strings.Cut(core, "+")
	return strings.Count(core, ".") == 2 && semver.IsValid(v)
}

func (m *migration) page(ctx context.Context, o *options, release string, page uint32, metadata bool, assetIDs ...string) (*code.PreviewReleaseImportResponse, error) {
	req := connect.NewRequest(&code.PreviewReleaseImportRequest{RepositoryId: m.Destination, ReleaseId: release, Page: page, MetadataOnly: metadata, AssetIds: assetIDs})
	resp, err := api.NewReleaseMigrationClient().PreviewReleaseImport(ctx, api.WithAuthenticationAndOrg(req, o.token, o.org))
	if err != nil {
		return nil, migrationError(err)
	}
	msg := resp.Msg
	id, err := strconv.ParseInt(msg.GithubRepositoryId, 10, 64)
	if err != nil || id <= 0 || msg.Upstream == "" || (m.Repository != 0 && m.Repository != id) || (m.Source != "" && !strings.EqualFold(m.Source, msg.Upstream)) {
		return nil, fmt.Errorf("GitHub mirror does not match the selected repository")
	}
	m.Repository = id
	m.Source = msg.Upstream
	return msg, nil
}

func parseRelease(row *code.PreviewReleaseImportResponse_PublishedRelease) (githubRelease, error) {
	id, err := strconv.ParseInt(row.GetId(), 10, 64)
	published, e := time.Parse(time.RFC3339, row.GetPublishedAt())
	if err != nil || id <= 0 || e != nil || published.IsZero() || row.GetTagName() == "" {
		return githubRelease{}, fmt.Errorf("invalid release in mirror preview")
	}
	return githubRelease{ID: id, Tag: row.TagName, Published: published, Prerelease: row.Prerelease}, nil
}

// The API filters drafts and incomplete assets after fetching each GitHub page.
// Allow empty intermediate pages, but bound retries if a server never advances.
type previewProgress struct {
	empty int
}

func (p *previewProgress) check(count int, more bool) error {
	if count > 0 || !more {
		p.empty = 0
		return nil
	}
	p.empty++
	if p.empty >= 10 {
		return fmt.Errorf("mirror preview returned 10 consecutive empty pages, retry the preview")
	}
	return nil
}

func (m *migration) selectReleases(ctx context.Context, o *options, s selection) error {
	var releases []githubRelease
	var progress previewProgress
	seen := map[int64]bool{}
	for page := uint32(1); ; page++ {
		msg, err := m.page(ctx, o, "", page, false)
		if err != nil {
			return err
		}
		if err := progress.check(len(msg.Releases), msg.HasMore); err != nil {
			return err
		}
		for _, row := range msg.Releases {
			r, err := parseRelease(row)
			if err != nil {
				return err
			}
			if seen[r.ID] {
				return fmt.Errorf("duplicate release %d, retry the preview", r.ID)
			}
			seen[r.ID] = true
			if s.matches(r) {
				releases = append(releases, r)
			}
		}
		if !msg.HasMore {
			break
		}
	}
	slices.SortFunc(releases, func(a, b githubRelease) int {
		if n := b.Published.Compare(a.Published); n != 0 {
			return n
		}
		return cmp.Compare(b.ID, a.ID)
	})
	m.Releases = []selectedRelease{}
	seenAssets := map[int64]bool{}
	for _, r := range releases[:min(len(releases), s.limit)] {
		if m.Latest == 0 && s.stable(r) {
			m.Latest = r.ID
		}
		selected := selectedRelease{githubRelease: r, Assets: []githubAsset{}}
		if !s.metadataOnly {
			assets, err := m.selectAssets(ctx, o, r.ID, s.skipAssets, seenAssets)
			if err != nil {
				return err
			}
			selected.Assets = assets
		}
		m.Releases = append(m.Releases, selected)
	}
	return m.validate()
}

func (m *migration) selectAssets(ctx context.Context, o *options, releaseID int64, exclude []int64, seen map[int64]bool) ([]githubAsset, error) {
	assets := []githubAsset{}
	var progress previewProgress
	for page := uint32(1); ; page++ {
		msg, err := m.page(ctx, o, strconv.FormatInt(releaseID, 10), page, false)
		if err != nil {
			return nil, err
		}
		if err := progress.check(len(msg.Assets), msg.HasMore); err != nil {
			return nil, err
		}
		for _, a := range msg.Assets {
			id, err := strconv.ParseInt(a.GetId(), 10, 64)
			if err != nil || id <= 0 || a.Name == "" || int64(a.Size) < 0 {
				return nil, fmt.Errorf("invalid asset in mirror preview")
			}
			if seen[id] {
				return nil, fmt.Errorf("duplicate asset %d, retry the preview", id)
			}
			seen[id] = true
			if !slices.Contains(exclude, id) {
				assets = append(assets, githubAsset{ID: id, Name: a.Name, Size: int64(a.Size), State: "uploaded", Digest: a.Digest, ContentType: a.ContentType})
			}
		}
		if !msg.HasMore {
			break
		}
	}
	return assets, nil
}
