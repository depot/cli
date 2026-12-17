package mr

import (
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

func newArtifact(o *options) *cobra.Command {
	var output string
	cmd := &cobra.Command{Use: "artifact", Short: "Manage Markdown artifacts on a merge request",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.PersistentFlags().StringVarP(&output, "output", "o", "", "Output format (json)")
	cmd.AddCommand(newArtifactPublish(o), newArtifactList(o), newArtifactView(o), newArtifactDelete(o))
	for _, sub := range cmd.Commands() {
		run := sub.RunE
		sub.RunE = func(c *cobra.Command, args []string) error {
			if output != "" && output != "json" {
				return fmt.Errorf("--output must be json")
			}
			o.json = o.json || output == "json"
			err := run(c, args)
			switch connect.CodeOf(err) {
			case connect.CodePermissionDenied:
				return fmt.Errorf("check the token's repository access and artifact permissions: %w", err)
			case connect.CodeAborted:
				return fmt.Errorf("run depot mr artifact list again and check the latest version before retrying: %w", err)
			}
			return err
		}
	}
	return cmd
}

func (t *target) artifactMR(cmd *cobra.Command, o *options, args []string, lookup func(*cobra.Command, string) (*code.GetMergeRequestResponse, error)) (*code.MergeRequest, error) {
	name, err := t.check(cmd, args)
	if err != nil {
		return nil, err
	}
	if err = o.authenticateFor(cmd, name); err != nil {
		return nil, err
	}
	var resp *code.GetMergeRequestResponse
	if name != "" {
		resp, err = lookup(cmd, name)
	} else {
		resp, err = o.getByID(cmd, t.id)
	}
	if err != nil {
		return nil, err
	}
	if resp.MergeRequest.RepositoryId == "" {
		return nil, fmt.Errorf("API returned no repository ID for merge request %s", resp.MergeRequest.Id)
	}
	return resp.MergeRequest, nil
}

func artifactNumber(arg string) (uint32, error) {
	n, err := strconv.ParseUint(arg, 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("artifact number must be a positive integer")
	}
	return uint32(n), nil
}

func artifactVersion(cmd *cobra.Command, flag string, n uint32) (*uint32, error) {
	if !cmd.Flags().Changed(flag) {
		return nil, nil
	}
	if n == 0 {
		return nil, fmt.Errorf("--%s must be positive", flag)
	}
	return &n, nil
}

func newArtifactPublish(o *options) *cobra.Command {
	var t target
	var body bodyFlags
	var name, commit, key string
	var attach []string
	var create, clear bool
	var expected uint32
	cmd := &cobra.Command{Use: "publish [branch]", Short: "Publish a Markdown artifact",
		Long: "Create a report or update your report with the same exact name on the current or specified branch. Omitting the commit keeps an existing association. New reports default to unpinned. The printed link always points to the published version.\n\nImage paths and relative --attach paths start in the report directory, or the working directory for standard input. Only explicitly attached images are uploaded. The original report stays unchanged.",
		Example: `  # Publish a report for the current branch
  depot mr artifact publish --name coverage --body-file report.md

  # Publish a report with two screenshots
  depot mr artifact publish --name checkout --body-file report.md --attach before.png --attach after.png

  # Create a report for a specific commit
  depot mr artifact publish --id <merge-request-id> --create-only --name coverage --body-file report.md --commit <commit-oid>`,
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("--name must not be blank")
			}
			if cmd.Flags().Changed("request-id") && strings.TrimSpace(key) == "" {
				return fmt.Errorf("--request-id must not be blank")
			}
			if key == "" {
				key = rand.Text()
			}
			version, err := artifactVersion(cmd, "expected-version", expected)
			if err != nil {
				return err
			}
			var oid *string
			if cmd.Flags().Changed("commit") {
				if strings.TrimSpace(commit) == "" {
					return fmt.Errorf("--commit must not be blank")
				}
				oid = &commit
			}
			text, _, err := body.read(cmd)
			if err != nil {
				return err
			}
			if len(text) == 0 || len(text) > 64*1024 {
				return fmt.Errorf("--body-file must contain 1 to 65536 bytes of Markdown")
			}
			mr, err := t.artifactMR(cmd, o, args, o.getOpenOrRefuse)
			if err != nil {
				return err
			}
			client := api.NewMergeRequestClient()
			text, err = o.attachScreenshots(cmd, mr, name, body.file, text, attach)
			if err != nil {
				return err
			}
			if len(text) > 64*1024 {
				return fmt.Errorf("Markdown exceeds 65536 bytes after replacing image paths")
			}
			if create {
				req := &code.CreateMergeRequestArtifactRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Name: name, Body: &text, CommitOid: oid, RequestId: key}
				return publishArtifact(cmd, o, req, client.CreateMergeRequestArtifact)
			}
			req := &code.UpdateMergeRequestArtifactRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Target: &code.UpdateMergeRequestArtifactRequest_Name{Name: name}, Body: &text, CommitOid: oid, ClearCommit: clear, AllowMissing: version == nil, ExpectedVersion: version, RequestId: key}
			return publishArtifact(cmd, o, req, client.UpdateMergeRequestArtifact)
		}}
	t.register(cmd)
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "Artifact name (required)")
	f.StringArrayVar(&attach, "attach", nil, "Screenshot referenced in the report (PNG, JPEG or WebP, repeatable)")
	f.StringVar(&body.file, "body-file", "", "Markdown file, or - for standard input (required)")
	f.StringVar(&commit, "commit", "", "Full commit OID to associate with this version")
	f.BoolVar(&clear, "clear-commit", false, "Remove the commit association")
	f.BoolVar(&create, "create-only", false, "Fail if you already have a report with this name")
	f.Uint32Var(&expected, "expected-version", 0, "Require this latest version before publishing")
	f.StringVar(&key, "request-id", "", "Retry key to reuse only for an identical publication (generated by default)")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("body-file")
	cmd.MarkFlagsMutuallyExclusive("commit", "clear-commit")
	cmd.MarkFlagsMutuallyExclusive("create-only", "clear-commit")
	cmd.MarkFlagsMutuallyExclusive("create-only", "expected-version")
	return cmd
}

type publication[R any] interface {
	*R
	proto.Message
	GetArtifact() *code.MergeRequestArtifact
}

func publishArtifact[Q, R any, P publication[R]](cmd *cobra.Command, o *options, req *Q, call func(context.Context, *connect.Request[Q]) (*connect.Response[R], error)) error {
	resp, err := call(cmd.Context(), request(o, req))
	if connect.CodeOf(err) == connect.CodeUnavailable && cmd.Context().Err() == nil {
		resp, err = call(cmd.Context(), request(o, req))
	}
	if err != nil {
		return err
	}
	msg := P(resp.Msg)
	if o.json {
		return o.writeJSON(cmd, msg)
	}
	return writeArtifact(cmd, msg.GetArtifact().GetSummary())
}

func versionLine(v *code.MergeRequestArtifactVersion) string {
	commit := printable(v.GetCommitOid())
	if commit == "" {
		commit = "unpinned"
	}
	return fmt.Sprintf("v%d  %s  %s  %s  %s", v.GetVersion(), commit, actorName(v.GetEditor()), v.GetCreatedAt().AsTime().Format(time.RFC3339), printable(v.GetUrl()))
}

func writeArtifact(cmd *cobra.Command, a *code.MergeRequestArtifactSummary) error {
	if a.GetSelectedVersion().GetUrl() == "" {
		return fmt.Errorf("API returned no artifact version link")
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "#%d  %s  (latest v%d)  %s\n", a.Number, printable(a.Name), a.LatestVersion, versionLine(a.SelectedVersion))
	return err
}

func newArtifactList(o *options) *cobra.Command {
	var t target
	req := &code.ListMergeRequestArtifactsRequest{}
	cmd := &cobra.Command{Use: "list [branch]", Short: "List merge request artifacts",
		Long: "List the latest version of each artifact. Filtering by commit selects the newest matching version or falls back to the newest unpinned version.",
		Example: `  # List reports on the current branch
  depot mr artifact list

  # Find reports for the head of another branch
  depot mr artifact list <branch> --commit current -o json`,
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			mr, err := t.artifactMR(cmd, o, args, o.get)
			if err != nil {
				return err
			}
			req.RepositoryId, req.MergeRequestId = mr.RepositoryId, mr.Id
			resp, err := api.NewMergeRequestClient().ListMergeRequestArtifacts(cmd.Context(), request(o, req))
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, resp.Msg)
			}
			for _, a := range resp.Msg.Artifacts {
				if err := writeArtifact(cmd, a); err != nil {
					return err
				}
			}
			return nextArtifactPage(cmd, resp.Msg.NextPageToken)
		}}
	t.register(cmd)
	req.Commit = cmd.Flags().String("commit", "all", "Select versions by commit (all, current or a full commit OID)")
	cmd.Flags().StringVar(&req.PageToken, "page-token", "", "Token for the next page of artifacts")
	return cmd
}

func nextArtifactPage(cmd *cobra.Command, token string) error {
	if token == "" {
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Next page: --page-token %s\n", printable(token))
	return err
}

func newArtifactView(o *options) *cobra.Command {
	var t target
	var history bool
	var version uint32
	req := &code.GetMergeRequestArtifactRequest{}
	cmd := &cobra.Command{Use: "view <number> [branch]", Short: "Show a Markdown artifact",
		Long: "Show the latest version by default. History includes versions across all commits, newest first.",
		Example: `  # Read a report and its history
  depot mr artifact view <number> --history

  # Read an earlier version as JSON
  depot mr artifact view <number> --version 1 -o json`,
		Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
			n, err := artifactNumber(args[0])
			if err != nil {
				return err
			}
			req.Version, err = artifactVersion(cmd, "version", version)
			if err != nil {
				return err
			}
			mr, err := t.artifactMR(cmd, o, args[1:], o.get)
			if err != nil {
				return err
			}
			req.RepositoryId, req.MergeRequestId, req.Number = mr.RepositoryId, mr.Id, n
			resp, err := api.NewMergeRequestClient().GetMergeRequestArtifact(cmd.Context(), request(o, req))
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, resp.Msg)
			}
			a := resp.Msg.Artifact
			if err := writeArtifact(cmd, a.GetSummary()); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), printableText(a.GetBody())); err != nil {
				return err
			}
			if history || req.PageToken != "" {
				for _, v := range resp.Msg.Versions {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), versionLine(v)); err != nil {
						return err
					}
				}
				return nextArtifactPage(cmd, resp.Msg.NextPageToken)
			}
			return nil
		}}
	t.register(cmd)
	cmd.Flags().Uint32Var(&version, "version", 0, "Version number to read")
	cmd.Flags().BoolVar(&history, "history", false, "Include version history")
	cmd.Flags().StringVar(&req.PageToken, "page-token", "", "Token for the next page of history")
	return cmd
}

func newArtifactDelete(o *options) *cobra.Command {
	var t target
	var expected uint32
	cmd := &cobra.Command{Use: "delete <number> [branch]", Short: "Delete a merge request artifact",
		Long: "Hide the numbered artifact and all its versions. Publishing the same name again creates a new number.",
		Example: `  # Delete a report on the current branch
  depot mr artifact delete <number>

  # Delete only if the latest version is still 2
  depot mr artifact delete <number> --id <merge-request-id> --expected-version 2`,
		Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
			n, err := artifactNumber(args[0])
			if err != nil {
				return err
			}
			version, err := artifactVersion(cmd, "expected-version", expected)
			if err != nil {
				return err
			}
			mr, err := t.artifactMR(cmd, o, args[1:], o.getOpenOrRefuse)
			if err != nil {
				return err
			}
			resp, err := api.NewMergeRequestClient().DeleteMergeRequestArtifact(cmd.Context(), request(o, &code.DeleteMergeRequestArtifactRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Target: &code.DeleteMergeRequestArtifactRequest_Number{Number: n}, ExpectedVersion: version}))
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, resp.Msg)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted artifact #%d\n", n)
			return err
		}}
	t.register(cmd)
	cmd.Flags().Uint32Var(&expected, "expected-version", 0, "Require this latest version before deleting")
	return cmd
}
