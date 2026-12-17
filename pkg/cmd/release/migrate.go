package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func (o *options) migrate() *cobra.Command {
	var s selection
	cmd := &cobra.Command{
		Use: "migrate", Args: cobra.NoArgs,
		Short: "Preview or import releases from a GitHub mirror",
		Long: `Preview published releases from the GitHub upstream of a ready Depot Code mirror.
Depot uses the organization's GitHub App to read releases and assets. You must
be a Depot organization admin. The destination defaults to the repository
inferred from Git remotes.

Select stable releases by publication date, newest first. GitHub prereleases and
version tags with prerelease suffixes are excluded by default. The newest selected stable release
is the intended latest, even if Depot already has a newer release. Use
--keep-latest when saving a backfill to leave the current selection unchanged.
Exclusions apply before the limit.

Supply a manifest path to freeze the selection locally. An existing manifest
replays the saved preview without contacting GitHub. Omit selection flags when
replaying and use a new path to make a different selection.
To replace deleted imports, save a new manifest with --reimport-deleted.
Review the listed replacements before execution. Each gets a new Depot ID.

Use --execute with a saved manifest to import or resume. Keep the .run.json file
created on first execution alongside the manifest. For older manifests, also
keep any existing .import.json file. Matching tags must already exist.
Depot verifies the selected files and metadata against GitHub, preserves the
original publication time and sets latest only after the batch succeeds.`,
		Example: `  # Preview stable releases with assets
  depot release migrate --repo depot/cli

  # Save a selection of versioned releases
  depot release migrate --repo depot/cli --semver --tag-prefix worker/v --manifest releases.json

  # Replay the saved selection
  depot release migrate --repo depot/cli --manifest releases.json

  # Import or resume the saved selection
  depot release migrate --repo depot/cli --manifest releases.json --execute`,
	}
	f := cmd.Flags()
	execute := f.Bool("execute", false, "Import or resume an existing manifest")
	manifest := f.String("manifest", "", "Save or reuse a local selection file")
	reimport := f.Bool("reimport-deleted", false, "Allow a new manifest to replace selected deleted imports")
	f.IntVar(&s.limit, "limit", 50, "Maximum number of releases")
	f.BoolVar(&s.includePre, "include-prereleases", false, "Include prereleases")
	f.BoolVar(&s.semverOnly, "semver", false, "Require full SemVer after removing the tag prefix and an optional v")
	f.StringVar(&s.prefix, "tag-prefix", "", "Require tags to start with this prefix")
	since := f.String("since", "", "Include releases published on or after this UTC date (YYYY-MM-DD)")
	before := f.String("before", "", "Include releases published before this UTC date (YYYY-MM-DD)")
	keepLatest := f.Bool("keep-latest", false, "Leave Depot latest unchanged when importing this selection")
	f.BoolVar(&s.metadataOnly, "metadata-only", false, "Exclude all assets")
	f.Int64SliceVar(&s.skipReleases, "exclude-release", nil, "Exclude a GitHub release ID (repeatable)")
	f.Int64SliceVar(&s.skipAssets, "exclude-asset", nil, "Exclude a GitHub asset ID (repeatable)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if *reimport && *manifest == "" {
			return fmt.Errorf("--reimport-deleted requires a new --manifest")
		}
		if s.limit < 1 {
			return fmt.Errorf("--limit must be positive")
		}
		var err error
		if f.Changed("since") {
			s.since, err = time.Parse(time.DateOnly, *since)
			if err != nil {
				return fmt.Errorf("--since must be YYYY-MM-DD")
			}
		}
		if f.Changed("before") {
			s.before, err = time.Parse(time.DateOnly, *before)
			if err != nil {
				return fmt.Errorf("--before must be YYYY-MM-DD")
			}
			if !s.before.After(s.since) {
				return fmt.Errorf("--before must be later than --since")
			}
		}
		dest, err := o.repositoryID(cmd)
		if err != nil {
			return err
		}
		m := migration{Version: 1, Destination: dest}
		if *manifest != "" {
			data, err := os.ReadFile(*manifest)
			if err == nil {
				for _, flag := range []string{"limit", "include-prereleases", "semver", "tag-prefix", "since", "before", "keep-latest", "metadata-only", "exclude-release", "exclude-asset", "reimport-deleted"} {
					if f.Changed(flag) {
						return fmt.Errorf("cannot use --%s with an existing manifest", flag)
					}
				}
				var saved migration
				if err := json.Unmarshal(data, &saved); err != nil {
					return fmt.Errorf("read manifest: %w", err)
				}
				if (saved.Version != 1 && saved.Version != 2) || saved.Source == "" || saved.Destination != dest || saved.Releases == nil {
					return fmt.Errorf("incompatible manifest or repository mismatch")
				}
				if *execute {
					return o.executeMigration(cmd, saved, *manifest, data)
				}
				return saved.preview(cmd, o.output)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if *execute {
			return fmt.Errorf("--execute requires an existing --manifest")
		}
		if err := m.selectReleases(cmd.Context(), o, s); err != nil {
			return err
		}
		if *keepLatest {
			m.Latest = 0
		}
		if *manifest != "" {
			m.Version = 2
			snapshot, err := o.freeze(cmd.Context(), &m, nil, *reimport)
			if err != nil {
				return err
			}
			m.Snapshot = &snapshot
			snapshot.ManifestHash, err = m.manifestHash()
			if err != nil {
				return err
			}
			if err := m.save(*manifest); err != nil {
				return err
			}
		}
		return m.preview(cmd, o.output)
	}
	return cmd
}

func (m migration) save(path string) error {
	return saveSelection(path, m)
}

func saveSelection(path string, value any) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".release-selection-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(value); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	// Publish atomically without replacing a concurrent invocation's selection.
	if err := os.Link(file.Name(), path); err != nil {
		return fmt.Errorf("publish manifest (choose an unused path on a filesystem supporting hard links): %w", err)
	}
	return nil
}

func (m migration) preview(cmd *cobra.Command, output string) error {
	var count int
	var size int64
	for _, r := range m.Releases {
		count += len(r.Assets)
		for _, a := range r.Assets {
			size += a.Size
		}
	}
	if output == "json" {
		return writeJSON(cmd, struct {
			migration
			ReleaseCount int   `json:"release_count"`
			AssetCount   int   `json:"asset_count"`
			Bytes        int64 `json:"total_bytes"`
		}{m, len(m.Releases), count, size})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GitHub %s → Depot %s\n", m.Source, m.Destination)
	latest := "none"
	for _, r := range m.Releases {
		if r.ID == m.Latest {
			latest = fmt.Sprintf("%q (ID %d)", r.Tag, r.ID)
		}
		fmt.Fprintf(&b, "%d  %q  %s  %d assets\n", r.ID, r.Tag, r.Published.Format(time.RFC3339), len(r.Assets))
		if m.Snapshot != nil {
			if id := m.Snapshot.Metadata[r.ID].ReplaceDeleted; id != "" {
				fmt.Fprintf(&b, "  Replaces deleted Depot release %q\n", id)
			}
		}
		for _, a := range r.Assets {
			fmt.Fprintf(&b, "  %d  %q  %d bytes\n", a.ID, a.Name, a.Size)
		}
	}
	fmt.Fprintf(&b, "%d releases, %d assets, %d bytes\nIntended latest: %s\n", len(m.Releases), count, size, latest)
	_, err := io.WriteString(cmd.OutOrStdout(), b.String())
	return err
}
