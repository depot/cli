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

	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	"github.com/spf13/cobra"
)

type options struct{ repo, org, token, output string }

func NewCmdRelease() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use: "release", Short: "Manage repository releases", Hidden: true,
		Long: "Select a repository by owner/name. For a repository without an owner prefix, use the organization ID as the owner. Use the release number shown by list to work with drafts and published releases.",
		Example: `  # Create a draft
  depot release create v1.0 --repo depot/cli --draft

  # View the latest release
  depot release view --repo depot/cli`,
	}
	f := cmd.PersistentFlags()
	f.StringVar(&o.repo, "repo", "", "Repository in owner/name form (required)")
	cmd.MarkPersistentFlagRequired("repo")
	f.StringVar(&o.org, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	f.StringVar(&o.token, "token", "", "Depot API token")
	f.StringVarP(&o.output, "output", "o", "", "Output format (json)")
	cmd.AddCommand(o.change(true), o.change(false), o.upload(), o.list(), o.view(), o.remove())
	return cmd
}

func (o *options) change(create bool) *cobra.Command {
	cmd := &cobra.Command{
		Use: "edit <number>", Short: "Edit or publish a release", Args: cobra.ExactArgs(1),
		Long: "Only supplied fields change. Publish a draft with --draft=false. To promote a prerelease, clear the prerelease flag in the same request.",
		Example: `  # Publish a draft as a prerelease
  depot release edit 42 --repo depot/cli --draft=false --prerelease

  # Promote a prerelease to latest
  depot release edit 42 --repo depot/cli --prerelease=false --latest`,
	}
	if create {
		cmd.Use = "create <tag>"
		cmd.Short = "Create a release"
		cmd.Long = "Publish a release or save a draft. A missing tag is created on publication at the selected target, which defaults to the repository's default branch."
		cmd.Example = `  # Save a draft
  depot release create v1.0 --repo depot/cli --draft

  # Publish and mark a release latest
  depot release create v1.1 --repo depot/cli --latest`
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
		} else {
			if err := number(args[0]); err != nil {
				return err
			}
			method, path = "PATCH", "/"+args[0]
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
		if len(fields) == 0 {
			return fmt.Errorf("specify at least one field to edit")
		}
		data, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		return o.request(cmd, method, path, bytes.NewReader(data), int64(len(data)))
	}
	return cmd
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
	return &cobra.Command{Use: "view [number]", Short: "Show a release or the latest release", Args: cobra.MaximumNArgs(1),
		Example: `  # Show the latest release
  depot release view --repo depot/cli

  # Show a release by number
  depot release view 42 --repo depot/cli`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := "latest"
			if len(args) > 0 {
				id = args[0]
				if err := number(id); err != nil {
					return err
				}
			}
			return o.request(cmd, "GET", "/"+id, nil, 0)
		}}
}

func (o *options) remove() *cobra.Command {
	cmd := &cobra.Command{Use: "delete <number>", Short: "Delete a release and its files", Args: cobra.ExactArgs(1),
		Long: "Permanently delete the release and its files. The Git tag stays in the repository.",
		Example: `  # Check the release before deleting it
  depot release view 42 --repo depot/cli

  # Delete the release
  depot release delete 42 --repo depot/cli --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := number(args[0]); err != nil {
				return err
			}
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				return fmt.Errorf("pass --yes to confirm deletion")
			}
			return o.request(cmd, "DELETE", "/"+args[0], nil, 0)
		}}
	cmd.Flags().Bool("yes", false, "Confirm permanent deletion")
	return cmd
}

func (o *options) upload() *cobra.Command {
	return &cobra.Command{Use: "upload <number> <file>", Short: "Upload a file to a release", Args: cobra.ExactArgs(2),
		Example: `  # Upload an archive
  depot release upload 42 cli.tar.gz --repo depot/cli

  # Print the uploaded file metadata as JSON
  depot release upload 42 checksums.txt --repo depot/cli -o json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := number(args[0]); err != nil {
				return err
			}
			file, err := os.Open(args[1])
			if err != nil {
				return err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("expected a regular file")
			}
			return o.request(cmd, "POST", "/"+args[0]+"/assets?name="+url.QueryEscape(filepath.Base(args[1])), file, info.Size())
		}}
}

func (o *options) request(cmd *cobra.Command, method, path string, body io.Reader, size int64) error {
	if o.output != "" && o.output != "json" {
		return fmt.Errorf("--output must be json")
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
	token, err := helpers.ResolveOrgAuth(cmd.Context(), o.token)
	if err != nil {
		return err
	}
	if token == "" {
		return fmt.Errorf("run `depot login` or set DEPOT_TOKEN")
	}
	base := strings.TrimRight(os.Getenv("DEPOT_API_URL"), "/")
	if base == "" {
		base = "https://api.depot.dev"
	}
	prefix, content := "/api/v3", "application/json"
	_, upload := body.(*os.File)
	if upload {
		prefix, content = "/api/uploads", "application/octet-stream"
		if size == 0 {
			body = http.NoBody
		}
	}
	req, err := http.NewRequestWithContext(cmd.Context(), method, base+prefix+"/repos/"+strings.Join(parts, "/")+"/releases"+path, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+token)
	if o.org == "" {
		o.org = config.GetCurrentOrganization()
	}
	if o.org != "" {
		req.Header.Set("X-Depot-Org", o.org)
	}
	if body != nil {
		req.Header.Set("Content-Type", content)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		var problem struct{ Message string }
		if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&problem) == nil && problem.Message != "" {
			return fmt.Errorf("%s: %s", res.Status, problem.Message)
		}
		return fmt.Errorf("%s", res.Status)
	}
	out := cmd.OutOrStdout()
	if method == "DELETE" {
		if o.output == "json" {
			return json.NewEncoder(out).Encode(map[string]bool{"deleted": true})
		}
		cmd.Println("Deleted release " + strings.TrimPrefix(path, "/"))
		return nil
	}
	var data json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&data); err != nil {
		return err
	}
	if o.output == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(data)
	}
	if upload {
		var asset struct{ Name string }
		if err := json.Unmarshal(data, &asset); err != nil {
			return err
		}
		cmd.Println("Uploaded " + asset.Name)
		return nil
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
