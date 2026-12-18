package release

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

type importer struct {
	*options
	client      codev1beta2connect.ReleaseMigrationServiceClient
	destination string
}

func quoteArgument(value string) string {
	if runtime.GOOS == "windows" { // PowerShell single-quoted strings escape apostrophes by doubling them.
		return "'" + strings.ReplaceAll(value, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (o *options) executeMigration(cmd *cobra.Command, m migration, path string, data []byte) error {
	if err := m.validate(); err != nil {
		return err
	}
	ctx := cmd.Context()
	s, err := o.snapshot(ctx, m, path, data)
	if err != nil {
		return err
	}
	for _, r := range m.Releases {
		if !commitOID.MatchString(s.Metadata[r.ID].Commit) || s.Metadata[r.ID].Fingerprint == "" {
			return fmt.Errorf("incomplete snapshot for release %d", r.ID)
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	resume := "depot release migrate --apply " + quoteArgument(absolute)
	if o.org != "" {
		resume += " --org " + quoteArgument(o.org)
	}
	if _, err := fmt.Fprintln(executionPreview(cmd, o.output), "Resume with", resume); err != nil {
		return err
	}
	run, err := o.startRun(ctx, m, s, path+".run.json", data)
	if err != nil {
		return err
	}
	i := importer{o, api.NewReleaseMigrationClient(), m.Destination}
	var latest *code.ReleaseImportScope
	skipped := 0
	// Keep processing oldest first so retries preserve the original import order.
	for n := range len(m.Releases) {
		r := m.Releases[len(m.Releases)-1-n]
		fmt.Fprintf(cmd.ErrOrStderr(), "[%d/%d] Importing %q (%d assets)\n", n+1, len(m.Releases), r.Tag, len(r.Assets))
		scope, complete, err := i.release(ctx, r, s.Metadata[r.ID], run.Existing[r.ID])
		if err != nil {
			return fmt.Errorf("%d of %d complete, stopped at %q (GitHub ID %d), %w. Resume with %s", n, len(m.Releases), r.Tag, r.ID, err, resume)
		}
		if complete {
			skipped++
			fmt.Fprintln(cmd.ErrOrStderr(), "Already published, skipped")
		}
		if r.ID == m.Latest {
			latest = scope
		}
	}
	summary := fmt.Sprintf("%d imported, %d already published", len(m.Releases)-skipped, skipped)
	if latest != nil {
		promotionError := func(err error) error {
			return fmt.Errorf("%s. Depot latest promotion failed: %w. Retry only after resolving the conflict or error. The saved latest check still applies. Resume with %s", summary, err, resume)
		}
		if err := ctx.Err(); err != nil {
			return promotionError(err)
		}
		resp, err := i.client.SetImportedReleaseLatest(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.SetImportedReleaseLatestRequest{Scope: latest, ExpectedLatestReleaseId: run.Latest}), o.token, o.org))
		if err != nil {
			if connect.CodeOf(err) == connect.CodeFailedPrecondition || connect.CodeOf(err) == connect.CodeAborted {
				return promotionError(fmt.Errorf("conflict with saved latest precondition or release state"))
			}
			return promotionError(migrationError(err))
		}
		r := resp.Msg.Release
		if r.GetId() != latest.ReleaseId || r.RepositoryId != m.Destination || r.Prerelease || r.Draft || !r.Latest || r.GetGithubSourceReleaseId() != fmt.Sprint(m.Latest) {
			return promotionError(fmt.Errorf("invalid latest release response"))
		}
	}
	if o.output == "json" {
		return writeJSON(cmd, map[string]int{"imported": len(m.Releases) - skipped, "skipped": skipped})
	}
	fmt.Fprintln(cmd.OutOrStdout(), summary)
	return nil
}

// Avoid echoing raw server errors, including opaque scope tokens and source metadata.
func migrationError(err error) error {
	if api.Unserved(err) {
		return fmt.Errorf("server does not support release migration")
	}
	switch connect.CodeOf(err) {
	case connect.CodeAlreadyExists:
		return fmt.Errorf("conflict with an existing tag or file")
	case connect.CodeFailedPrecondition:
		return fmt.Errorf("import conflict, check the ready GitHub mirror, source metadata, matching tags, Depot edits and latest selection")
	case connect.CodeResourceExhausted:
		return fmt.Errorf("release migration limit reached, check GitHub rate limits and retry later")
	case connect.CodeAborted:
		return fmt.Errorf("concurrent import in progress, retry later")
	case connect.CodeCanceled:
		return context.Canceled
	case connect.CodePermissionDenied:
		return fmt.Errorf("permission denied, check Depot administrator access and GitHub App access to the mirror")
	}
	return fmt.Errorf("release migration failed (%s)", connect.CodeOf(err))
}

func (i importer) release(ctx context.Context, src selectedRelease, meta releaseMetadata, prior priorPublication) (*code.ReleaseImportScope, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	selection := &code.ReleaseImportSelection{ReleaseId: strconv.FormatInt(src.ID, 10), AssetIds: src.assetIDs(), Fingerprint: meta.Fingerprint}
	if meta.ReplaceDeleted != "" {
		selection.ReplaceDeletedReleaseId = &meta.ReplaceDeleted
	}
	resp, err := i.client.FindOrCreateReleaseDraft(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.FindOrCreateReleaseDraftRequest{RepositoryId: i.destination, Selection: selection}), i.token, i.org))
	if err != nil {
		return nil, false, migrationError(err)
	}
	scope, r := resp.Msg.Scope, resp.Msg.Release
	matches := func(r *code.Release) bool {
		return r != nil && r.Id == scope.ReleaseId && r.RepositoryId == i.destination && r.GetGithubSourceReleaseId() == selection.ReleaseId && r.TagName == src.Tag && r.TargetCommitOid == meta.Commit && r.Prerelease == src.Prerelease
	}
	if scope.GetScopeToken() == "" || scope.ReleaseId == "" || scope.RepositoryId != i.destination || !matches(r) {
		return nil, false, fmt.Errorf("missing or mismatched import scope or release")
	}
	missing := make(map[string]*githubAsset)
	for n, id := range selection.AssetIds {
		missing[id] = &src.Assets[n]
	}
	for _, a := range resp.Msg.Assets {
		id := a.GetGithubSourceAssetId()
		if !verifiedAsset(scope, missing[id], a) {
			return nil, false, fmt.Errorf("unexpected or incomplete attachment")
		}
		delete(missing, id)
	}
	verifyPublished := func(published *code.Release, existing priorPublication) error {
		if !matches(published) || published.Draft || !published.PublishedAt.IsValid() {
			return fmt.Errorf("invalid published release response")
		}
		date := published.PublishedAt.AsTime()
		if !date.Equal(src.Published) && !(published.Id == existing.ID && date.Equal(existing.Published)) {
			return fmt.Errorf("Depot publication time differs from the frozen GitHub release")
		}
		return nil
	}
	if !r.Draft {
		if len(missing) > 0 {
			return nil, false, fmt.Errorf("published import is incomplete")
		}
		if err := verifyPublished(r, prior); err != nil {
			return nil, false, err
		}
		return scope, true, nil
	}
	group, transferCtx := errgroup.WithContext(ctx)
	group.SetLimit(5)
	for _, id := range selection.AssetIds {
		if missing[id] == nil || transferCtx.Err() != nil {
			continue
		}
		group.Go(func() error {
			if err := transferCtx.Err(); err != nil {
				return err
			}
			res, err := i.client.ImportReleaseAsset(transferCtx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.ImportReleaseAssetRequest{Scope: scope, GithubSourceAssetId: id}), i.token, i.org))
			if err != nil {
				return fmt.Errorf("asset %s: %w", id, migrationError(err))
			}
			if !verifiedAsset(scope, missing[id], res.Msg.Asset) {
				return fmt.Errorf("asset %s failed verification", id)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	final, err := i.client.FinalizeReleaseImport(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.FinalizeReleaseImportRequest{Scope: scope}), i.token, i.org))
	if err != nil {
		return nil, false, migrationError(err)
	}
	if err := verifyPublished(final.Msg.Release, priorPublication{}); err != nil {
		return nil, false, err
	}
	return scope, false, nil
}

func verifiedAsset(scope *code.ReleaseImportScope, want *githubAsset, a *code.ReleaseAsset) bool {
	return want != nil && a.GetId() != "" && a.ReleaseId == scope.ReleaseId && a.GetGithubSourceAssetId() == strconv.FormatInt(want.ID, 10) && a.UploadedAt != nil && a.Name == want.Name && a.Size == uint64(want.Size) && (want.Digest == "" || a.Sha256 == strings.TrimPrefix(want.Digest, "sha256:"))
}
