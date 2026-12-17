package release

import (
	"context"
	"fmt"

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

func (o *options) executeMigration(cmd *cobra.Command, m migration, path string, data []byte) error {
	if err := m.validate(); err != nil {
		return err
	}
	ctx := cmd.Context()
	s, err := o.snapshot(ctx, m, path+".import.json", data)
	if err != nil {
		return err
	}
	for _, r := range m.Releases {
		if !commitOID.MatchString(s.Metadata[r.ID].Commit) {
			return fmt.Errorf("incomplete snapshot for release %d", r.ID)
		}
	}
	i := importer{o, api.NewReleaseMigrationClient(), m.Destination}
	var latest *code.ReleaseImportScope
	skipped := 0
	// Preview is newest first. Depot assigns publication time at finalization,
	// so publish oldest first to preserve the relative order within this batch.
	for n := range len(m.Releases) {
		r := m.Releases[len(m.Releases)-1-n]
		fmt.Fprintf(cmd.ErrOrStderr(), "[%d/%d] Importing %q (%d assets)\n", n+1, len(m.Releases), r.Tag, len(r.Assets))
		scope, complete, err := i.release(ctx, s.source(r))
		if err != nil {
			return fmt.Errorf("%d of %d complete, stopped at %q (GitHub ID %d), resume with the same manifest: %w", n, len(m.Releases), r.Tag, r.ID, err)
		}
		if complete {
			skipped++
			fmt.Fprintln(cmd.ErrOrStderr(), "Already published, skipped")
		}
		if r.ID == m.Latest {
			latest = scope
		}
	}
	if latest != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, err := i.client.SetImportedReleaseLatest(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.SetImportedReleaseLatestRequest{Scope: latest, ExpectedLatestReleaseId: s.Latest}), o.token, o.org))
		if err != nil {
			return fmt.Errorf("all releases complete, setting latest failed: %w", migrationError(err))
		}
		r := resp.Msg.Release
		if r.GetId() != latest.ReleaseId || r.RepositoryId != m.Destination || r.Prerelease || r.Draft || !r.Latest || r.GetGithubSourceReleaseId() != fmt.Sprint(m.Latest) {
			return fmt.Errorf("invalid latest release response")
		}
	}
	if o.output == "json" {
		return writeJSON(cmd, map[string]int{"imported": len(m.Releases) - skipped, "skipped": skipped})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%d imported, %d already published\n", len(m.Releases)-skipped, skipped)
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

func (i importer) release(ctx context.Context, src *code.GitHubReleaseSource) (*code.ReleaseImportScope, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	resp, err := i.client.FindOrCreateReleaseDraft(ctx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.FindOrCreateReleaseDraftRequest{RepositoryId: i.destination, Source: src}), i.token, i.org))
	if err != nil {
		return nil, false, migrationError(err)
	}
	scope, r := resp.Msg.Scope, resp.Msg.Release
	matches := func(r *code.Release) bool {
		return r != nil && r.Id == scope.ReleaseId && r.RepositoryId == i.destination && r.GetGithubSourceReleaseId() == src.ReleaseId && r.TagName == src.TagName && r.TargetCommitOid == src.TargetCommitOid && r.Prerelease == src.Prerelease
	}
	if scope.GetScopeToken() == "" || scope.ReleaseId == "" || scope.RepositoryId != i.destination || !matches(r) {
		return nil, false, fmt.Errorf("missing or mismatched import scope or release")
	}
	missing := make(map[string]*code.GitHubReleaseSource_Asset)
	for _, a := range src.Selection.Assets {
		missing[a.AssetId] = a
	}
	for _, a := range resp.Msg.Assets {
		id := a.GetGithubSourceAssetId()
		if !verifiedAsset(scope, missing[id], a) {
			return nil, false, fmt.Errorf("unexpected or incomplete attachment")
		}
		delete(missing, id)
	}
	if !r.Draft {
		if len(missing) > 0 || r.PublishedAt == nil {
			return nil, false, fmt.Errorf("published import is incomplete")
		}
		return scope, true, nil
	}
	group, transferCtx := errgroup.WithContext(ctx)
	group.SetLimit(5)
	for _, a := range src.Selection.Assets {
		if missing[a.AssetId] == nil || transferCtx.Err() != nil {
			continue
		}
		group.Go(func() error {
			if err := transferCtx.Err(); err != nil {
				return err
			}
			res, err := i.client.ImportReleaseAsset(transferCtx, api.WithAuthenticationAndOrg(connect.NewRequest(&code.ImportReleaseAssetRequest{Scope: scope, GithubSourceAssetId: a.AssetId}), i.token, i.org))
			if err != nil {
				return fmt.Errorf("asset %s: %w", a.AssetId, migrationError(err))
			}
			if !verifiedAsset(scope, a, res.Msg.Asset) {
				return fmt.Errorf("asset %s failed verification", a.AssetId)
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
	published := final.Msg.Release
	if !matches(published) || published.Draft || published.PublishedAt == nil {
		return nil, false, fmt.Errorf("invalid published release response")
	}
	return scope, false, nil
}

func verifiedAsset(scope *code.ReleaseImportScope, want *code.GitHubReleaseSource_Asset, a *code.ReleaseAsset) bool {
	return want != nil && a.GetId() != "" && a.ReleaseId == scope.ReleaseId && a.GetGithubSourceAssetId() == want.AssetId && a.UploadedAt != nil && a.Name == want.Name && a.Size == want.Size && (want.Sha256 == "" || a.Sha256 == want.Sha256)
}
