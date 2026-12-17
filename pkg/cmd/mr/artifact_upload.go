package mr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

func hashArtifactFile(file *os.File, path string) (*code.MergeRequestArtifactFile, error) {
	media := map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp"}[strings.ToLower(filepath.Ext(path))]
	if media == "" {
		return nil, fmt.Errorf("--attach %q must be PNG, JPEG or WebP", path)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > maxAssetBytes {
		return nil, fmt.Errorf("--attach %q must be a regular file containing 1 byte to 100 MiB", path)
	}
	h := sha256.New()
	if _, err = io.CopyN(h, file, info.Size()); err != nil {
		return nil, err
	}
	return &code.MergeRequestArtifactFile{Filename: filepath.Base(path), MediaType: media, Size: uint32(info.Size()), Sha256: hex.EncodeToString(h.Sum(nil))}, nil
}

// Keep each rooted descriptor open through transfer, including signature refresh.
func (o *options) uploadArtifactFiles(ctx context.Context, mr *code.MergeRequest, name string, root *os.Root, paths []string) ([]string, error) {
	client := api.NewMergeRequestClient()
	begin := &code.BeginMergeRequestArtifactAssetUploadsRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Target: &code.BeginMergeRequestArtifactAssetUploadsRequest_Name{Name: name}}
	var files []*os.File
	for _, p := range paths {
		info, err := root.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("--attach %q must be a regular file", p)
		}
		file, err := root.Open(p)
		if err != nil {
			return nil, err
		}
		defer func() { _ = file.Close() }()
		meta, err := hashArtifactFile(file, p)
		if err != nil {
			return nil, err
		}
		begin.Files = append(begin.Files, meta)
		files = append(files, file)
	}
	negotiate := func(req *code.BeginMergeRequestArtifactAssetUploadsRequest) ([]*code.MergeRequestArtifactAssetUpload, error) {
		resp, err := client.BeginMergeRequestArtifactAssetUploads(ctx, request(o, req))
		if err != nil {
			return nil, err
		}
		if len(resp.Msg.Uploads) != len(req.Files) {
			return nil, fmt.Errorf("API returned an incomplete upload batch")
		}
		return resp.Msg.Uploads, nil
	}
	uploads, err := negotiate(begin)
	if err != nil {
		return nil, err
	}
	complete := &code.CompleteMergeRequestArtifactAssetUploadsRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Target: &code.CompleteMergeRequestArtifactAssetUploadsRequest_Name{Name: name}}
	for i, u := range uploads {
		for attempt := 0; ; attempt++ {
			if u.GetAssetId() == "" {
				return nil, fmt.Errorf("API returned no asset ID for %q", paths[i])
			}
			if u.UploadUrl == "" {
				break
			}
			expired, err := putArtifactFile(ctx, files[i], begin.Files[i], u)
			if err != nil {
				return nil, fmt.Errorf("upload %q: %w", paths[i], err)
			}
			if !expired {
				break
			}
			if attempt > 0 {
				return nil, fmt.Errorf("upload signature expired for %q", paths[i])
			}
			refresh, err := negotiate(&code.BeginMergeRequestArtifactAssetUploadsRequest{RepositoryId: mr.RepositoryId, MergeRequestId: mr.Id, Target: begin.Target, Files: begin.Files[i : i+1]})
			if err != nil {
				return nil, err
			}
			u = refresh[0]
		}
		complete.AssetIds = append(complete.AssetIds, u.AssetId)
	}
	resp, err := retry(ctx, func() (*connect.Response[code.CompleteMergeRequestArtifactAssetUploadsResponse], error) {
		return client.CompleteMergeRequestArtifactAssetUploads(ctx, request(o, complete))
	})
	if err != nil {
		return nil, err
	}
	if len(resp.Msg.Urls) != len(files) {
		return nil, fmt.Errorf("API returned an incomplete list of asset URLs")
	}
	for i, raw := range resp.Msg.Urls {
		u, err := url.Parse(raw)
		if err != nil || !allowedScheme(u) || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/api/code/mr-artifact-assets/") || !strings.HasSuffix(u.Path, "/"+mr.RepositoryId+"/"+complete.AssetIds[i]) {
			return nil, fmt.Errorf("API returned an invalid asset URL for %q", paths[i])
		}
	}
	return resp.Msg.Urls, nil
}

// putArtifactFile reports whether to request a fresh signature. Never log the signed URL.
func putArtifactFile(ctx context.Context, file *os.File, meta *code.MergeRequestArtifactFile, u *code.MergeRequestArtifactAssetUpload) (bool, error) {
	if u.ExpiresAt != nil && !u.ExpiresAt.AsTime().After(time.Now()) {
		return true, nil
	}
	size := int64(meta.Size)
	digest, _ := hex.DecodeString(meta.Sha256)
	body := &checkedBody{file: io.NewSectionReader(file, 0, size), hash: sha256.New(), remaining: size, digest: digest}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.UploadUrl, body)
	if err != nil || !allowedScheme(req.URL) || req.URL.Host == "" || req.URL.User != nil {
		return false, fmt.Errorf("invalid signed upload URL")
	}
	req.ContentLength = size
	req.Header.Set("Expect", "100-continue")
	for k, v := range u.Headers {
		req.Header.Set(k, v)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("signed PUT failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusForbidden {
		return true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("signed PUT returned HTTP %d", resp.StatusCode)
	}
	return false, nil
}
