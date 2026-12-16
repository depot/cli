package mr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/coderepo"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/runtoken"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type options struct {
	org, token, repo string
	json             bool
	// turn is set in a Dispatch sandbox whose only credential is the turn's own: nothing explicit, no login.
	turn bool
	// linkOrg is the organization the token acts in, looked up once when none is selected.
	linkOrg   string
	linkAsked bool
}

func NewCmdMR() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use: "mr", Short: "Manage merge requests",
		Long: "Manage merge requests in Depot Code repositories.\n\n" +
			"Commands authenticate with --token or DEPOT_TOKEN, or else the login from `depot login`. The token can be a user token, an organization token or the token of a Depot CI job. A Depot CI job has its own token in DEPOT_TOKEN, so a step needs no other.\n\n" +
			"Repository commands infer the Depot repository from local Git remotes. Pass --repo to select a Depot repository ID instead, and --org if it is not the current organization. With no organization selected, an organization token or a CI job token acts in its own organization.",
		Example: `  # Open a merge request for the current branch
  depot mr create --title "Fix the flaky test" --body-file description.md

  # List the open merge requests of the repository
  depot mr list

  # Comment on the merge request of a branch
  depot mr comment <branch> --body "Rebased on main"`,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.PersistentFlags().StringVar(&o.repo, "repo", "", "Depot repository ID (inferred from Git remotes when omitted)")
	cmd.PersistentFlags().StringVar(&o.org, "org", "", "Organization ID (defaults to the current organization)")
	cmd.PersistentFlags().StringVar(&o.token, "token", "", "Depot API token")
	cmd.PersistentFlags().BoolVar(&o.json, "json", false, "Print the API response as JSON")
	cmd.AddCommand(newCreate(o), newView(o), newMerge(o), newApprove(o), newComment(o), newList(o))
	cmd.AddCommand(newViewer(o), newReview(o), newReviews(o), newDismissReview(o), newDiscardReview(o))
	cmd.AddCommand(newDiff(o), newCommits(o), newFile(o), newCheckout(o))
	cmd.AddCommand(newEdit(o), newClose(o), newReopen(o))
	cmd.AddCommand(newEditComment(o), newDeleteComment(o), newThreads(o), newReply(o), newResolve(o, true), newResolve(o, false))
	queue := newQueue(o)
	artifact := newArtifact(o)
	cmd.AddCommand(queue, artifact)
	for _, sub := range append(append(cmd.Commands(), queue.Commands()...), artifact.Commands()...) {
		run := sub.RunE
		sub.RunE = func(c *cobra.Command, args []string) error { return helpers.TurnRefused(run(c, args), o.turn) }
	}
	return cmd
}

// authenticate resolves the token and the repository: --repo, or else the checkout's Git remotes.
func (o *options) authenticate(cmd *cobra.Command) error {
	if err := o.authenticateUser(cmd); err != nil {
		return err
	}
	if o.repo != "" {
		return nil
	}
	if o.turn {
		return fmt.Errorf("--repo is required in an agent session: pass the Depot repository ID from the repository list this session's Depot Code tools give")
	}
	repo, org, err := coderepo.InferOrg(cmd, o.org, o.token, "")
	if err != nil {
		return err
	}
	o.repo, o.org = repo, org
	return nil
}

// authenticateFor skips the repository when the merge request is named by ID: no branch lookup needs it.
func (o *options) authenticateFor(cmd *cobra.Command, branch string) error {
	if branch == "" {
		return o.authenticateUser(cmd)
	}
	return o.authenticate(cmd)
}

func (o *options) authenticateUser(cmd *cobra.Command) error {
	if cmd.Flags().Changed("repo") && strings.TrimSpace(o.repo) == "" {
		return fmt.Errorf("--repo must not be blank; provide the Depot repository ID")
	}
	return o.login(cmd)
}

// login is authenticate for the commands that name a comment, which the API finds without a repository.
func (o *options) login(cmd *cobra.Command) error {
	if o.org == "" {
		o.org = config.GetCurrentOrganization()
	}
	// A Dispatch turn acts with the permissions of the person it works for; the API decides what that allows (DEP-9399).
	resolve := helpers.ResolveOrgAuth
	if o.turn = helpers.OnlyATurnToken(o.token); o.turn {
		resolve = helpers.ResolveTurnReadAuth
	}
	var err error
	o.token, err = resolve(cmd.Context(), o.token)
	if err != nil {
		return err
	}
	if o.token == "" {
		return fmt.Errorf("missing token; run `depot login`, or pass a user token, an organization token or a Depot CI job token with --token or DEPOT_TOKEN")
	}
	return nil
}

func request[T any](o *options, message *T) *connect.Request[T] {
	return api.WithAuthenticationAndOrg(connect.NewRequest(message), o.token, o.org)
}

// writeJSON prints the API response, with a webUrl added to each merge request it holds.
func (o *options) writeJSON(cmd *cobra.Command, message proto.Message) error {
	data, err := protojson.Marshal(message)
	if err != nil {
		return err
	}
	if data, err = o.withWebURLs(cmd, data); err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, data, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), out.String())
	return err
}

// withWebURLs rewrites a response object in its own key order, linking mergeRequest and each of mergeRequests.
func (o *options) withWebURLs(cmd *cobra.Command, data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var fields [][]byte
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		switch key {
		case "mergeRequest":
			value = o.linked(cmd, value)
		case "mergeRequests":
			var rows []json.RawMessage
			if err := json.Unmarshal(value, &rows); err != nil {
				return nil, err
			}
			linked := make([][]byte, len(rows))
			for i, row := range rows {
				linked[i] = o.linked(cmd, row)
			}
			value = []byte("[" + string(bytes.Join(linked, []byte(","))) + "]")
		}
		fields = append(fields, []byte(fmt.Sprintf("%q:%s", key, value)))
	}
	return []byte("{" + string(bytes.Join(fields, []byte(","))) + "}"), nil
}

// linked adds webUrl to one merge request object, unless the API sent one or the address is not known.
func (o *options) linked(cmd *cobra.Command, raw []byte) []byte {
	var mr struct{ ID, RepositoryID, WebURL string }
	if json.Unmarshal(raw, &mr) != nil || mr.WebURL != "" {
		return raw
	}
	link, err := json.Marshal(o.webURL(cmd, &code.MergeRequest{Id: mr.ID, RepositoryId: mr.RepositoryID}))
	if err != nil || string(link) == `""` {
		return raw
	}
	return []byte(strings.TrimSuffix(string(raw), "}") + `,"webUrl":` + string(link) + "}")
}

// webURL is the dashboard address of mr, or "" when its organization cannot be determined.
// With no organization selected it is the one the token acts in, which the API is asked for once.
func (o *options) webURL(cmd *cobra.Command, mr *code.MergeRequest) string {
	org := o.org
	if org == "" && !o.linkAsked {
		o.linkAsked = true
		if o.linkOrg = runtoken.Org(o.token); o.linkOrg == "" {
			if resp, err := api.NewMergeRequestClient().GetViewer(cmd.Context(), request(o, &code.GetViewerRequest{})); err == nil {
				o.linkOrg = resp.Msg.OrgId
			}
		}
		if o.linkOrg == "" {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Could not determine the organization, so no web URL is shown; pass --org to include it")
		}
	}
	if org == "" {
		org = o.linkOrg
	}
	return coderepo.MergeRequestWebURL(org, mr.GetRepositoryId(), mr.GetId())
}

func git(cmd *cobra.Command, args ...string) (string, error) {
	out, err := exec.CommandContext(cmd.Context(), "git", args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func branch(cmd *cobra.Command, args []string) (string, error) {
	var name string
	if len(args) > 0 {
		name = args[0]
	} else {
		ref, err := git(cmd, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || !strings.HasPrefix(ref, "refs/heads/") {
			return "", fmt.Errorf("cannot determine the current branch; check out a branch or specify one explicitly")
		}
		// Abbreviated refs can include "heads/" when a tag shares the branch name.
		name = strings.TrimPrefix(ref, "refs/heads/")
	}
	// Check the full ref without interpreting revision expressions or @{-1}.
	if name == "" || strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("invalid branch name %q", name)
	}
	if _, err := git(cmd, "check-ref-format", "refs/heads/"+name); err != nil {
		return "", fmt.Errorf("invalid branch name %q", name)
	}
	return name, nil
}

// get finds the merge request of a branch: the open one, or else the most recently created closed or merged one.
func (o *options) get(cmd *cobra.Command, name string) (*code.GetMergeRequestResponse, error) {
	return o.find(cmd, name, false, false)
}

// getOpen finds only the open merge request of a branch: a closed or merged one is not_found.
func (o *options) getOpen(cmd *cobra.Command, name string) (*code.GetMergeRequestResponse, error) {
	return o.findOpen(cmd, name, false)
}

// findOpen is getOpen, plus overlaps when asked.
func (o *options) findOpen(cmd *cobra.Command, name string, overlaps bool) (*code.GetMergeRequestResponse, error) {
	resp, err := o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: o.head(name), IncludeOverlaps: overlaps})
	if err == nil && resp.MergeRequest.State != code.MergeRequest_STATE_OPEN {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no open merge request for branch %q", name))
	}
	return resp, err
}

func (o *options) head(name string) *code.GetMergeRequestRequest_Head {
	return &code.GetMergeRequestRequest_Head{Head: &code.GetMergeRequestRequest_HeadRef{RepositoryId: o.repo, HeadRef: name}}
}

// find is get, plus readiness and overlaps when each is asked for.
func (o *options) find(cmd *cobra.Command, name string, readiness, overlaps bool) (*code.GetMergeRequestResponse, error) {
	resp, err := o.fetch(cmd, &code.GetMergeRequestRequest{Lookup: o.head(name), IncludeReadiness: readiness, IncludeOverlaps: overlaps})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, fmt.Errorf("no merge request found for branch %q in repository %s: %w", name, o.repo, err)
	}
	return resp, err
}

// requireState names the selected merge request when its state prevents the operation.
func requireState(mr *code.MergeRequest, name string, want code.MergeRequest_State) error {
	if mr.State == want {
		return nil
	}
	if name == "" {
		return fmt.Errorf("merge request %s is %s, not %s", mr.Id, stateName(mr.State), stateName(want))
	}
	return fmt.Errorf("merge request %s for branch %q is %s, not %s", mr.Id, name, stateName(mr.State), stateName(want))
}

// getOpenOrRefuse is get for commands that change an open merge request: it names a closed or merged one and stops.
func (o *options) getOpenOrRefuse(cmd *cobra.Command, name string) (*code.GetMergeRequestResponse, error) {
	found, err := o.get(cmd, name)
	if err != nil {
		return nil, err
	}
	return found, requireState(found.MergeRequest, name, code.MergeRequest_STATE_OPEN)
}

func (o *options) fetch(cmd *cobra.Command, req *code.GetMergeRequestRequest) (*code.GetMergeRequestResponse, error) {
	resp, err := api.NewMergeRequestClient().GetMergeRequest(cmd.Context(), request(o, req))
	if err != nil {
		return nil, err
	}
	if resp.Msg.MergeRequest == nil || resp.Msg.MergeRequest.Id == "" {
		return nil, fmt.Errorf("API returned no merge request")
	}
	return resp.Msg, nil
}

// writeMR prints a merge request, with webURL as a line of its own unless it is empty.
func writeMR(cmd *cobra.Command, mr *code.MergeRequest, webURL string) error {
	if mr == nil || mr.Id == "" {
		return fmt.Errorf("API returned no merge request")
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\nState: %s\nHead: %s (%s)\nBase: %s\n", mr.Id, mr.Title,
		strings.ToLower(strings.TrimPrefix(mr.State.String(), "STATE_")), mr.HeadRef, mr.HeadOid, mr.BaseRef)
	if err != nil {
		return err
	}
	if mr.HeadBranchDeleted {
		if _, err = fmt.Fprintln(cmd.OutOrStdout(), "Head branch deleted"); err != nil {
			return err
		}
	}
	if _, err = io.WriteString(cmd.OutOrStdout(), webURLLine(webURL)); err != nil {
		return err
	}
	if mr.Body != "" {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", mr.Body)
	}
	return err
}

func webURLLine(webURL string) string {
	if webURL == "" {
		return ""
	}
	return "Web URL: " + webURL + "\n"
}

func newCreate(o *options) *cobra.Command {
	var title, head, base string
	var body bodyFlags
	var attachmentPaths []string
	cmd := &cobra.Command{Use: "create", Short: "Open a merge request for the current branch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(title) == "" {
				return fmt.Errorf("--title is required and must not be blank")
			}
			var args []string
			if cmd.Flags().Changed("head") {
				args = []string{head}
			}
			name, err := branch(cmd, args)
			if err != nil {
				return err
			}
			baseRef, err := baseFlag(cmd, base)
			if err != nil {
				return err
			}
			text, _, err := body.read(cmd)
			if err != nil {
				return err
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			assets, err := readAssets(attachmentPaths)
			if err != nil {
				return err
			}
			req := &code.CreateMergeRequestRequest{RepositoryId: o.repo, HeadRef: name, Title: title, Body: text, BaseRef: baseRef}
			if len(assets) == 0 {
				return o.createWith(cmd, req, nil)
			}
			// Only an open merge request is reused; a closed or merged one leaves the branch free for a new one.
			existing, err := o.getOpen(cmd, name)
			if err == nil {
				if err := baseMatches(existing.MergeRequest, baseRef); err != nil {
					return err
				}
				return o.attachToExisting(cmd, existing.MergeRequest, assets)
			}
			if connect.CodeOf(err) != connect.CodeNotFound {
				return err
			}
			return o.saveWithAssets(cmd, name, "", "merge request was not created", assets, func(uploaded, _ []attachment) error {
				return o.createWith(cmd, req, uploaded)
			})
		},
	}
	cmd.Flags().StringVar(&title, "title", "", "Merge request title (required)")
	body.register(cmd, "Merge request description")
	cmd.Flags().StringVar(&head, "head", "", "Source branch (defaults to the current branch)")
	cmd.Flags().StringVar(&base, "base", "", "Destination branch (defaults to the repository default branch)")
	cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "image" {
			name = "attach"
		}
		return pflag.NormalizedName(name)
	})
	cmd.Flags().StringArrayVar(&attachmentPaths, "attach", nil, "Attach a file (repeatable; images, video and common document, text, code and archive files, each up to 100 MiB, at most ten per command; --image is an alias)")
	return cmd
}

// createWith opens the merge request with the uploaded attachments appended to its description.
func (o *options) createWith(cmd *cobra.Command, req *code.CreateMergeRequestRequest, uploaded []attachment) error {
	withRefs := proto.Clone(req).(*code.CreateMergeRequestRequest)
	for _, attachment := range uploaded {
		withRefs.Body += attachment.markdown()
	}
	resp, err := o.create(cmd, withRefs)
	if err != nil {
		return err
	}
	// Create returns an MR opened during the uploads unchanged, without the new references.
	refs := strings.TrimSpace(strings.TrimPrefix(withRefs.Body, req.Body))
	if !strings.Contains(resp.MergeRequest.Body, refs) {
		return fmt.Errorf("merge request %s was opened for this branch during the upload and the attachments were not added; run the command again", resp.MergeRequest.Id)
	}
	return o.writeCreated(cmd, resp)
}

// attachToExisting appends attachments to the description of the branch's open
// merge request. CreateMergeRequest returns that MR unchanged, so it cannot attach them.
func (o *options) attachToExisting(cmd *cobra.Command, mr *code.MergeRequest, assets []localAsset) error {
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Branch %s already has merge request %s; adding attachments to its description (title and body text are unchanged)\n", mr.HeadRef, mr.Id)
	unchanged := fmt.Sprintf("merge request %s was not changed", mr.Id)
	return o.saveWithAssets(cmd, mr.HeadRef, mr.Id, unchanged, assets, func(uploaded, earlier []attachment) error {
		return o.appendAttachments(cmd, mr, uploaded, earlier)
	})
}

// appendAttachments adds uploaded to the description. earlier holds the first
// upload of the same files, when uploaded are new copies of them.
func (o *options) appendAttachments(cmd *cobra.Command, mr *code.MergeRequest, uploaded, earlier []attachment) error {
	// Uploads take a while; append to the description as it is now, not as it was before them.
	current, err := o.findOpen(cmd, mr.HeadRef, true)
	if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return fmt.Errorf("attach to merge request %s: %w", mr.Id, err)
	}
	if err != nil || current.MergeRequest.Id != mr.Id {
		return fmt.Errorf("merge request %s is no longer the open merge request for %s; run the command again", mr.Id, mr.HeadRef)
	}
	// A repeated upload returns the same URL, so a re-run adds only what is missing.
	body := current.MergeRequest.Body
	for index, attachment := range uploaded {
		attached := strings.Contains(body, attachment.url) || (index < len(earlier) && strings.Contains(body, earlier[index].url))
		if !attached {
			body += attachment.markdown()
		}
	}
	if body == current.MergeRequest.Body {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Merge request %s already has these attachments; nothing to add\n", mr.Id)
		return o.writeCreated(cmd, &code.CreateMergeRequestResponse{MergeRequest: current.MergeRequest, Overlaps: current.Overlaps})
	}
	resp, err := api.NewMergeRequestClient().UpdateMergeRequest(cmd.Context(), request(o, &code.UpdateMergeRequestRequest{
		MergeRequestId: mr.Id, Body: &body,
	}))
	if err != nil {
		return fmt.Errorf("attach to merge request %s: %w", mr.Id, err)
	}
	return o.writeCreated(cmd, &code.CreateMergeRequestResponse{MergeRequest: resp.Msg.MergeRequest, Overlaps: current.Overlaps})
}

// writeCreated prints what create produced: the merge request, any others touching the same files,
// and its web address as the last line.
func (o *options) writeCreated(cmd *cobra.Command, created *code.CreateMergeRequestResponse) error {
	if o.json {
		return o.writeJSON(cmd, created)
	}
	if err := writeMR(cmd, created.MergeRequest, ""); err != nil {
		return err
	}
	if text := overlapText(created.Overlaps); text != "" {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "\n%s", text); err != nil {
			return err
		}
	}
	if link := o.webURL(cmd, created.MergeRequest); link != "" {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", link)
		return err
	}
	return nil
}

func newView(o *options) *cobra.Command {
	var t target
	var noOverlaps bool
	cmd := &cobra.Command{Use: "view [branch]", Short: "Show a merge request (defaults to the current branch)", Args: cobra.MaximumNArgs(1),
		Long: "Show a merge request.\nA branch, by default the current one, names its open merge request, or else its most recently created closed or merged one.\nPass --id to show any other; `depot mr list --state all --head <branch>` prints the IDs.\nPass --no-overlaps to leave out the overlapping merge requests, which cost a comparison with every other open one: a script that polls for readiness should.",
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := t.check(cmd, args)
			if err != nil {
				return err
			}
			if err := o.authenticateFor(cmd, name); err != nil {
				return err
			}
			response, err := o.getWithReadiness(cmd, name, t.id, !noOverlaps)
			if err != nil {
				return err
			}
			if o.json {
				return o.writeJSON(cmd, response)
			}
			queued := ""
			if response.MergeRequest.State == code.MergeRequest_STATE_OPEN {
				queued = o.queueLine(cmd, response.MergeRequest)
			}
			return writeView(cmd, response, o.standings(cmd, response.MergeRequest.Id), o.webURL(cmd, response.MergeRequest), queued)
		},
	}
	t.register(cmd)
	cmd.Flags().BoolVar(&noOverlaps, "no-overlaps", false, "Leave out the overlapping merge requests")
	return cmd
}
