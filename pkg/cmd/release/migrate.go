package release

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func (o *options) migrate() *cobra.Command {
	var s selection
	cmd := &cobra.Command{
		Use: "migrate [owner/name]", Args: cobra.MaximumNArgs(1),
		Short: "Preview or import releases from a GitHub mirror",
		Long: `Preview published releases from the GitHub upstream of a ready Depot Code mirror.
Depot uses the organization's GitHub App to read releases and assets. You must
be a Depot organization admin. The destination defaults to the repository
inferred from Git remotes.

Filters apply before the limit, newest first. Stable releases are selected by
default. Matching tags must exist. Import runs oldest first and preserves
publication times. Depot latest stays unchanged unless you select
--keep-latest=false to promote the newest selected stable release after import.

Review the preview and confirm to import. Without a terminal or with JSON
output, use --yes to import. Keep the printed plan and its .run.json file
together for retries. Applying a plan uses its saved repository and latest
policy. For legacy --manifest files, keep any .import.json file too.
To replace deleted imports, review a new plan saved with --reimport-deleted.
Each replacement gets a new Depot ID.`,
		Example: `  # Review and confirm an import
  depot release migrate depot/cli

  # Preview without importing
  depot release migrate depot/cli --dry-run

  # Save a filtered selection for later
  depot release migrate depot/cli --semver --tag-prefix worker/v --save-plan releases.json

  # Import or resume the saved selection
  depot release migrate --apply releases.json`,
	}
	f := cmd.Flags()
	yes := f.Bool("yes", false, "Import without prompting after preview")
	dry := f.Bool("dry-run", false, "Stop after preview")
	save := f.String("save-plan", "", "Save a new plan without importing")
	apply := f.String("apply", "", "Import or resume a saved plan")
	execute := f.Bool("execute", false, "Import or resume an existing manifest")
	manifest := f.String("manifest", "", "Save or reuse a local selection file")
	cmd.MarkFlagsMutuallyExclusive("save-plan", "apply", "manifest")
	cmd.MarkFlagsMutuallyExclusive("execute", "apply")
	cmd.MarkFlagsMutuallyExclusive("execute", "save-plan")
	reimport := f.Bool("reimport-deleted", false, "Allow a new manifest to replace selected deleted imports")
	f.IntVar(&s.limit, "limit", 50, "Maximum number of releases")
	f.BoolVar(&s.includePre, "include-prereleases", false, "Include prereleases")
	f.BoolVar(&s.semverOnly, "semver", false, "Require full SemVer after removing the tag prefix and an optional v")
	f.StringVar(&s.prefix, "tag-prefix", "", "Require tags to start with this prefix")
	since := f.String("since", "", "Include releases published on or after this UTC date (YYYY-MM-DD)")
	before := f.String("before", "", "Include releases published before this UTC date (YYYY-MM-DD)")
	keepLatest := f.Bool("keep-latest", true, "Leave Depot latest unchanged when importing this selection")
	f.BoolVar(&s.metadataOnly, "metadata-only", false, "Exclude all assets")
	f.Int64SliceVar(&s.skipReleases, "exclude-release", nil, "Exclude a GitHub release ID (repeatable)")
	f.Int64SliceVar(&s.skipAssets, "exclude-asset", nil, "Exclude a GitHub asset ID (repeatable)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 {
			if cmd.Flags().Changed("repo") && o.repo != args[0] {
				return fmt.Errorf("destination conflicts with --repo")
			}
			if err := cmd.Flags().Set("repo", args[0]); err != nil {
				return err
			}
		}
		for name, value := range map[string]string{"save-plan": *save, "apply": *apply, "manifest": *manifest} {
			if f.Changed(name) && value == "" {
				return fmt.Errorf("--%s requires a path", name)
			}
		}
		if *yes && (*save != "" || (*manifest != "" && !*execute)) && !*dry {
			return fmt.Errorf("--yes cannot import with --save-plan or preview-only --manifest, use --apply to import a saved plan")
		}
		if *execute && *manifest == "" {
			return fmt.Errorf("--execute requires an existing --manifest")
		}
		if *reimport && *manifest == "" && *save == "" {
			return fmt.Errorf("--reimport-deleted requires a new --manifest or --save-plan")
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
		path := *manifest
		if *apply != "" {
			path = *apply
		}
		if path != "" {
			data, err := os.ReadFile(path)
			if err == nil {
				return o.savedMigration(cmd, path, data, *apply != "", (*execute || *apply != "") && !*dry)
			}
			if !errors.Is(err, os.ErrNotExist) || *apply != "" {
				return err
			}
			if *execute {
				return fmt.Errorf("--execute requires an existing --manifest")
			}
		}
		dest, err := o.repositoryID(cmd)
		if err != nil {
			return err
		}
		m := migration{Version: 1, Destination: dest}
		if err := m.selectReleases(cmd.Context(), o, s); err != nil {
			return err
		}
		if *keepLatest {
			m.Latest = 0
		}
		if *save != "" {
			path = *save
		}
		interactive := o.output == "" && terminal(cmd.InOrStdin()) && terminal(cmd.OutOrStdout())
		if path == "" && (*dry || (!*yes && (!interactive || len(m.Releases) == 0))) {
			return m.preview(cmd.OutOrStdout(), o.output)
		}
		m.Version = 2
		m.Organization = o.org
		snapshot, err := o.freeze(cmd.Context(), &m, nil, *reimport)
		if err != nil {
			return err
		}
		m.Snapshot = &snapshot
		snapshot.ManifestHash, err = m.manifestHash()
		if err != nil {
			return err
		}
		if path != "" {
			if err := m.save(path); err != nil {
				return err
			}
			return m.preview(cmd.OutOrStdout(), o.output)
		}
		if err := m.preview(executionPreview(cmd, o.output), ""); err != nil {
			return err
		}
		if !*yes {
			ok, err := confirmImport(cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil || !ok {
				return err
			}
		}
		return o.importSelection(cmd, m)
	}
	return cmd
}

func (o *options) importSelection(cmd *cobra.Command, m migration) error {
	root, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(root, "depot", "release-migrations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	runDir, err := os.MkdirTemp(dir, "import-")
	if err != nil {
		return err
	}
	path := filepath.Join(runDir, "releases.json")
	if err := m.save(path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return o.executeMigration(cmd, m, path, data)
}

func (o *options) savedMigration(cmd *cobra.Command, path string, data []byte, apply, execute bool) error {
	f := cmd.Flags()
	for _, flag := range []string{"limit", "include-prereleases", "semver", "tag-prefix", "since", "before", "keep-latest", "metadata-only", "exclude-release", "exclude-asset", "reimport-deleted"} {
		if f.Changed(flag) {
			return fmt.Errorf("cannot use --%s with an existing manifest or plan", flag)
		}
	}
	var saved migration
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	if (saved.Version != 1 && saved.Version != 2) || saved.Source == "" || saved.Destination == "" || saved.Releases == nil {
		return fmt.Errorf("incompatible manifest")
	}
	if apply && saved.Version == 2 && !cmd.Flags().Changed("org") {
		o.org = saved.Organization
	}
	if apply && !cmd.Flags().Changed("repo") {
		if err := o.authenticate(cmd); err != nil {
			return err
		}
	} else {
		dest, err := o.repositoryID(cmd)
		if err != nil {
			return err
		}
		if saved.Destination != dest {
			return fmt.Errorf("destination repository mismatch with saved plan")
		}
	}
	if apply && !execute {
		if err := saved.validate(); err != nil {
			return err
		}
		if saved.Version == 2 {
			if _, err := o.snapshot(cmd.Context(), saved, path, data); err != nil {
				return err
			}
		}
	}
	if execute {
		if err := saved.preview(executionPreview(cmd, o.output), ""); err != nil {
			return err
		}
		return o.executeMigration(cmd, saved, path, data)
	}
	return saved.preview(cmd.OutOrStdout(), o.output)
}

func terminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

func executionPreview(cmd *cobra.Command, output string) io.Writer {
	if output == "json" {
		return cmd.ErrOrStderr()
	}
	return cmd.OutOrStdout()
}

func confirmImport(in io.Reader, out io.Writer) (bool, error) {
	if _, err := fmt.Fprint(out, "Import these releases? [y/N] "); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err == io.EOF {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	answer := strings.TrimSpace(line)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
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
	if err := file.Sync(); err != nil {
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

func (m migration) preview(out io.Writer, output string) error {
	var count int
	var size int64
	for _, r := range m.Releases {
		count += len(r.Assets)
		for _, a := range r.Assets {
			size += a.Size
		}
	}
	if output == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(struct {
			migration
			ReleaseCount int   `json:"release_count"`
			AssetCount   int   `json:"asset_count"`
			Bytes        int64 `json:"total_bytes"`
		}{m, len(m.Releases), count, size})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GitHub %s → Depot %s\n", m.Source, m.Destination)
	latest := "unchanged"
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
	fmt.Fprintf(&b, "%d releases, %d assets, %d bytes\nDepot latest: %s\n", len(m.Releases), count, size, latest)
	_, err := io.WriteString(out, b.String())
	return err
}
