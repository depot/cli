package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/depot/cli/pkg/coderepo"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	"github.com/spf13/cobra"
)

type options struct {
	repo, org, token, output string
	byNumber                 bool
	repoID                   string
	base, resource           string
}

func NewCmdRelease() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use: "release", Short: "Manage repository releases", Hidden: true,
		Long: "Infer the repository from Git remotes or pass --repo owner/name. For a repository without an owner prefix, use the organization ID as the owner. Select releases by tag, including numeric tags, or pass --number with the release number shown by list.",
		Example: `  # Create a draft
  depot release create v1.0 --draft

  # View the latest release
  depot release view --repo depot/cli`,
	}
	f := cmd.PersistentFlags()
	f.StringVarP(&o.repo, "repo", "R", "", "Repository in owner/name form (inferred from Git remotes when omitted)")
	f.StringVar(&o.org, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	f.StringVar(&o.token, "token", "", "Depot API token")
	f.StringVarP(&o.output, "output", "o", "", "Output format (json)")
	cmd.AddCommand(o.change(true), o.list(), o.generateNotes(), o.assets(), o.migrate())
	for _, sub := range []*cobra.Command{o.change(false), o.upload(), o.view(), o.remove()} {
		sub.Flags().BoolVar(&o.byNumber, "number", false, "Interpret the release argument as a number instead of a tag")
		cmd.AddCommand(sub)
	}
	return cmd
}

type notesRange struct {
	prefix, previous string
}

func (r *notesRange) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&r.prefix, "tag-prefix", "", "Limit previous tags to this prefix")
	cmd.Flags().StringVar(&r.previous, "previous-tag", "", "Start after this tag")
}

func (r notesRange) addTo(fields map[string]any) {
	if r.prefix != "" {
		fields["tag_prefix"] = r.prefix
	}
	if r.previous != "" {
		fields["previous_tag_name"] = r.previous
	}
}

func (o *options) generateNotes() *cobra.Command {
	var tags notesRange
	cmd := &cobra.Command{
		Use: "generate-notes <tag>", Short: "Generate Markdown release notes", Args: cobra.ExactArgs(1),
		Long: "Preview changes since the previous tag without creating a release. For a new tag, the target defaults to the repository's default branch.",
		Example: `  # Preview notes for an existing tag
  depot release generate-notes v1.2.0

  # Compare worker tags on the main branch
  depot release generate-notes worker/v2 --target main --tag-prefix worker/`,
	}
	tags.flags(cmd)
	target := cmd.Flags().String("target", "", "Branch or commit for a new tag")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(args[0]) == "" {
			return fmt.Errorf("expected a release tag")
		}
		fields := map[string]any{"tag_name": args[0]}
		tags.addTo(fields)
		if *target != "" {
			fields["target_commitish"] = *target
		}
		return o.sendFields(cmd, "POST", "/generate-notes", fields)
	}
	return cmd
}

func (o *options) change(create bool) *cobra.Command {
	var tags notesRange
	var generate, share bool
	cmd := &cobra.Command{
		Use: "edit <tag>", Short: "Edit or publish a release", Args: cobra.ExactArgs(1),
		Long: "Only supplied fields change. Publish a draft with --draft=false. To promote a prerelease, clear the prerelease flag in the same request.",
		Example: `  # Publish a draft as a prerelease
  depot release edit v1.0 --draft=false --prerelease

  # Promote a prerelease to latest
  depot release edit v1.0 --prerelease=false --latest`,
	}
	if create {
		tags.flags(cmd)
		cmd.Flags().BoolVar(&share, "share-assets", false, "Publicly share matching assets on this draft or prerelease")
		cmd.Flags().BoolVar(&generate, "generate-notes", false, "Append generated notes after any supplied notes")
		cmd.Use = "create <tag>"
		cmd.Short = "Create a release"
		cmd.Long = "Publish a release or save a draft. A missing tag is created on publication at the selected target, which defaults to the repository's default branch."
		cmd.Example = `  # Save a draft
  depot release create v1.0 --draft --generate-notes

  # Publish and mark a release latest
  depot release create v1.1 --repo depot/cli --latest

  # Create a draft in CI and publicly share matching files, including future uploads
  depot release create v1.2 --repo depot/cli --draft --share-assets -o json`
	}
	f := cmd.Flags()
	title := f.String("title", "", "Release title")
	notes := f.String("notes", "", "Release notes in Markdown")
	target := f.String("target", "", "Branch or commit for a new tag")
	draft := f.Bool("draft", false, "Save as a draft")
	pre := f.Bool("prerelease", false, "Mark as a prerelease")
	latest := f.Bool("latest", false, "Set as the latest release")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if *latest && (*draft || *pre) {
			return fmt.Errorf("--latest requires a published release that is not a prerelease")
		}
		fields := map[string]any{}
		method, path := "POST", ""
		if create {
			fields["tag_name"] = args[0]
			if generate {
				fields["generate_release_notes"] = true
				tags.addTo(fields)
			} else if f.Changed("tag-prefix") || f.Changed("previous-tag") {
				return fmt.Errorf("--tag-prefix and --previous-tag require --generate-notes")
			}
		} else {
			method = "PATCH"
		}
		if f.Changed("title") {
			fields["name"] = *title
		}
		if f.Changed("notes") {
			fields["body"] = *notes
		}
		if f.Changed("target") {
			fields["target_commitish"] = *target
		}
		if f.Changed("draft") {
			fields["draft"] = *draft
		}
		if f.Changed("prerelease") {
			fields["prerelease"] = *pre
		}
		if f.Changed("latest") {
			fields["make_latest"] = *latest
		}
		if share {
			if !*draft && !*pre {
				return fmt.Errorf("--share-assets requires --draft or --prerelease")
			}
			return o.createShared(cmd, sharedRelease{TagName: args[0], Title: *title, Notes: *notes, Target: *target, Draft: *draft, Prerelease: *pre}, generate, tags)
		}
		if len(fields) == 0 {
			return fmt.Errorf("specify at least one field to edit")
		}
		if !create {
			id, err := o.resolve(cmd, args[0])
			if err != nil {
				return err
			}
			path = "/" + id
		}
		return o.sendFields(cmd, method, path, fields)
	}
	return cmd
}

func (o *options) sendFields(cmd *cobra.Command, method, path string, fields map[string]any) error {
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return o.request(cmd, method, path, bytes.NewReader(data), int64(len(data)))
}

func number(s string) error {
	if n, err := strconv.ParseUint(s, 10, 53); err != nil || n == 0 {
		return fmt.Errorf("expected a positive release number")
	}
	return nil
}

func (o *options) list() *cobra.Command {
	var page int
	cmd := &cobra.Command{Use: "list", Short: "List repository releases", Args: cobra.NoArgs,
		Example: `  # List the first 30 releases
  depot release list --repo depot/cli

  # Read the next page as JSON
  depot release list --repo depot/cli --page 2 -o json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if page < 1 {
				return fmt.Errorf("--page must be positive")
			}
			return o.request(cmd, "GET", "?page="+strconv.Itoa(page), nil, 0)
		}}
	cmd.Flags().IntVar(&page, "page", 1, "Page of 30 releases to fetch")
	return cmd
}

func (o *options) view() *cobra.Command {
	return &cobra.Command{Use: "view [tag]", Short: "Show a release or the latest release", Args: cobra.MaximumNArgs(1),
		Example: `  # Show the latest release
  depot release view --repo depot/cli

  # Show a release by tag
  depot release view v1.0`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := "latest"
			if len(args) > 0 {
				var err error
				id, err = o.resolve(cmd, args[0])
				if err != nil {
					return err
				}
			} else if o.byNumber {
				return fmt.Errorf("--number requires a release number")
			}
			tag := ""
			if len(args) > 0 && !o.byNumber {
				tag = args[0]
			}
			return o.viewDetail(cmd, id, tag)
		}}
}

func (o *options) remove() *cobra.Command {
	cmd := &cobra.Command{Use: "delete <tag>", Short: "Delete a release and its files", Args: cobra.ExactArgs(1),
		Long: "Permanently delete the release and its files. The Git tag stays in the repository.",
		Example: `  # Check the release before deleting it
  depot release view v1.0

  # Delete the release
  depot release delete v1.0 --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				return fmt.Errorf("pass --yes to confirm deletion")
			}
			id, err := o.resolve(cmd, args[0])
			if err != nil {
				return err
			}
			return o.request(cmd, "DELETE", "/"+id, nil, 0)
		}}
	cmd.Flags().Bool("yes", false, "Confirm permanent deletion")
	return cmd
}

func (o *options) upload() *cobra.Command {
	return &cobra.Command{Use: "upload <tag> <file> [<file>...]", Short: "Upload files to a release", Args: cobra.MinimumNArgs(2),
		Long: "Upload files in order. If an upload fails, earlier uploads remain on the release. JSON output is an array when uploading multiple files.",
		Example: `  # Upload an archive and its checksums
  depot release upload v1.0 cli.tar.gz checksums.txt

  # Upload all files in a directory
  depot release upload v1.0 dist/* --repo depot/cli`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := o.resolve(cmd, args[0])
			if err != nil {
				return err
			}
			var assets []json.RawMessage
			for _, name := range args[1:] {
				data, err := o.uploadFile(cmd, id, name)
				if err != nil {
					return fmt.Errorf("upload %s: %w", name, err)
				}
				if o.output == "json" {
					assets = append(assets, data)
					continue
				}
				var asset struct{ Name string }
				if err := json.Unmarshal(data, &asset); err != nil {
					return err
				}
				cmd.Println("Uploaded " + asset.Name)
			}
			if len(assets) == 1 {
				return writeJSON(cmd, assets[0])
			}
			if len(assets) > 1 {
				return writeJSON(cmd, assets)
			}
			return nil
		}}
}

func (o *options) uploadFile(cmd *cobra.Command, id, name string) (json.RawMessage, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular file")
	}
	return o.do(cmd, "POST", "/"+id+"/assets?name="+url.QueryEscape(filepath.Base(name)), file, info.Size())
}

// The tag endpoint omits drafts. Search visible releases so a draft can be
// uploaded and published by tag before the Git tag exists.
func (o *options) resolve(cmd *cobra.Command, tag string) (string, error) {
	if o.byNumber {
		return tag, number(tag)
	}
	if tag == "" {
		return "", fmt.Errorf("expected a release tag")
	}
	for page := 1; ; page++ {
		data, err := o.do(cmd, "GET", "?per_page=100&page="+strconv.Itoa(page), nil, 0)
		if err != nil {
			return "", err
		}
		var rows []release
		if err := json.Unmarshal(data, &rows); err != nil {
			return "", err
		}
		for _, r := range rows {
			if r.Tag == tag {
				id := strconv.Itoa(r.ID)
				return id, number(id)
			}
		}
		if len(rows) < 100 {
			return "", fmt.Errorf("no release found for tag %q", tag)
		}
	}
}

func (o *options) authenticate(cmd *cobra.Command) error {
	if o.output != "" && o.output != "json" {
		return fmt.Errorf("--output must be json")
	}
	token, err := helpers.ResolveOrgAuth(cmd.Context(), o.token)
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("run `depot login` or set DEPOT_TOKEN")
	}
	o.token = token
	if o.org == "" {
		o.org = config.GetCurrentOrganization()
	}
	return nil
}

func (o *options) prepare(cmd *cobra.Command) error {
	if err := o.authenticate(cmd); err != nil {
		return err
	}
	if !cmd.Flags().Changed("repo") {
		repo, err := coderepo.InferRepository(cmd, o.org, o.token, "")
		if err != nil {
			return fmt.Errorf("cannot infer repository from Git remotes, pass --repo owner/name: %w", err)
		}
		o.repoID = repo.Id
		o.org = repo.OrgId
		o.repo = repo.CanonicalName
		if !strings.Contains(o.repo, "/") {
			o.repo = o.org + "/" + o.repo
		}
	}
	parts := strings.Split(o.repo, "/")
	if len(parts) != 2 {
		return fmt.Errorf("--repo must be owner/name")
	}
	for i, p := range parts {
		if strings.TrimSpace(p) == "" || p == "." || p == ".." {
			return fmt.Errorf("--repo must be owner/name")
		}
		parts[i] = url.PathEscape(p)
	}
	base := strings.TrimRight(os.Getenv("DEPOT_API_URL"), "/")
	if base == "" {
		base = "https://api.depot.dev"
	}

	o.resource = "/repos/" + strings.Join(parts, "/") + "/releases"
	o.base = base
	return nil
}

func (o *options) do(cmd *cobra.Command, method, path string, body io.Reader, size int64) (json.RawMessage, error) {
	if o.base == "" {
		if err := o.prepare(cmd); err != nil {
			return nil, err
		}
	}
	prefix, content := "/api/v3", "application/json"
	_, upload := body.(*os.File)
	if upload {
		prefix, content = "/api/uploads", "application/octet-stream"
		if size == 0 {
			body = http.NoBody
		}
	}
	return o.send(cmd, method, prefix+o.resource+path, content, body, size)
}

func (o *options) send(cmd *cobra.Command, method, path, content string, body io.Reader, size int64) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(cmd.Context(), method, o.base+path, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	rpc := strings.HasPrefix(path, releaseService)
	if rpc {
		req.Header.Set("Connect-Protocol-Version", "1")
	}
	req.Header.Set("Authorization", "Bearer "+o.token)
	if o.org != "" {
		req.Header.Set("X-Depot-Org", o.org)
	}
	if body != nil {
		req.Header.Set("Content-Type", content)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		var problem struct{ Code, Message string }
		decodeErr := json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&problem)
		if rpc && (problem.Code == "unimplemented" || (problem.Code == "" && (res.StatusCode == 404 || res.StatusCode == 501))) {
			return nil, errUnsupported
		}
		if decodeErr == nil && problem.Message != "" {
			if rpc && problem.Code == "failed_precondition" {
				return nil, fmt.Errorf("%s: %s (check release view before retrying)", problem.Code, problem.Message)
			}
			return nil, fmt.Errorf("%s: %s", res.Status, problem.Message)
		}
		return nil, fmt.Errorf("%s", res.Status)
	}

	if method == "DELETE" {
		return nil, nil
	}
	var data json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
		return nil, err
	}
	return data, nil
}

func writeJSON(cmd *cobra.Command, data any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(data)
}

func (o *options) request(cmd *cobra.Command, method, path string, body io.Reader, size int64) error {
	data, err := o.do(cmd, method, path, body, size)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if method == "DELETE" {
		if o.output == "json" {
			return json.NewEncoder(out).Encode(map[string]bool{"deleted": true})
		}
		cmd.Println("Deleted release " + strings.TrimPrefix(path, "/"))
		return nil
	}
	if o.output == "json" {
		return writeJSON(cmd, data)
	}
	if path == "/generate-notes" {
		var notes struct{ Body string }
		if err := json.Unmarshal(data, &notes); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, notes.Body)
		return err
	}
	return printReleases(out, data, strings.HasPrefix(path, "?"))
}

type release struct {
	ID                        int
	Tag                       string `json:"tag_name"`
	Name, Body                string
	Draft, Prerelease, Latest bool
	Assets                    []struct{ Name string }
}

func printReleases(out io.Writer, data []byte, list bool) error {
	var rows []release
	if list {
		if err := json.Unmarshal(data, &rows); err != nil {
			return err
		}
	} else {
		var r release
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		rows = []release{r}
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NUMBER\tTAG\tSTATE\tTITLE")
	for _, r := range rows {
		state := "published"
		switch {
		case r.Draft:
			state = "draft"
		case r.Prerelease:
			state = "prerelease"
		case r.Latest:
			state = "latest"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", r.ID, r.Tag, state, r.Name)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if !list {
		if rows[0].Body != "" {
			fmt.Fprintln(out, rows[0].Body)
		}
		for _, a := range rows[0].Assets {
			fmt.Fprintln(out, a.Name)
		}
	}
	return nil
}
