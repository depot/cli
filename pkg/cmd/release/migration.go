package release

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

type migration struct {
	Version     int               `json:"version"`
	Source      string            `json:"github_repository"`
	Destination string            `json:"depot_repository_id"`
	Releases    []selectedRelease `json:"releases"`
	Latest      int64             `json:"latest_release_id,omitempty"`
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

func (s selection) stable(r githubRelease) bool {
	tag := strings.TrimPrefix(r.Tag, s.prefix)
	v := "v" + strings.TrimPrefix(tag, "v")
	return !r.Prerelease && semver.Prerelease(v) == ""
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

func (m *migration) selectReleases(ctx context.Context, s selection) error {
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	path := "https://api.github.com/repos/" + m.Source + "/releases"
	releases, err := githubPages[githubRelease](ctx, path, token)
	if err != nil {
		return err
	}
	releases = slices.DeleteFunc(releases, func(r githubRelease) bool { return !s.matches(r) })
	slices.SortFunc(releases, func(a, b githubRelease) int {
		if n := b.Published.Compare(a.Published); n != 0 {
			return n
		}
		return cmp.Compare(b.ID, a.ID)
	})
	m.Releases = []selectedRelease{}
	for _, r := range releases[:min(len(releases), s.limit)] {
		if m.Latest == 0 && s.stable(r) {
			m.Latest = r.ID
		}
		selected := selectedRelease{githubRelease: r, Assets: []githubAsset{}}
		if !s.metadataOnly {
			assets, err := githubPages[githubAsset](ctx, fmt.Sprintf("%s/%d/assets", path, r.ID), token)
			if err != nil {
				return err
			}
			for _, a := range assets {
				if !slices.Contains(s.skipAssets, a.ID) {
					selected.Assets = append(selected.Assets, a)
				}
			}
		}
		m.Releases = append(m.Releases, selected)
	}
	return nil
}

// Construct each URL locally so pagination cannot forward the token elsewhere.
func githubPages[T interface{ sourceID() int64 }](ctx context.Context, path, token string) ([]T, error) {
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var items []T
	seen := map[int64]bool{}
	for page := 1; ; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("GitHub metadata request for %s page %d returned HTTP %d; check repository access and GH_TOKEN", req.URL.Path, page, resp.StatusCode)
		}
		var batch []T
		err = json.NewDecoder(resp.Body).Decode(&batch)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode GitHub metadata: %w", err)
		}
		for _, item := range batch {
			id := item.sourceID()
			if id <= 0 || seen[id] {
				return nil, fmt.Errorf("invalid or duplicate GitHub ID %d on %s; retry the preview", id, req.URL.Path)
			}
			seen[id] = true
			items = append(items, item)
		}
		if !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			return items, nil
		}
	}
}
func (r githubRelease) sourceID() int64 { return r.ID }
func (a githubAsset) sourceID() int64   { return a.ID }
