package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	cachev1 "github.com/depot/cli/pkg/proto/depot/cache/v1"
	"github.com/depot/cli/pkg/proto/depot/cache/v1/cachev1connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

type cacheTestHandler struct {
	cachev1connect.UnimplementedCacheServiceHandler

	presignedURL string
	createErr    error
	finalizeErr  error
	createCalls  int
	finalizeCall int
}

func (h *cacheTestHandler) CreateEntry(
	_ context.Context,
	_ *connect.Request[cachev1.CreateEntryRequest],
) (*connect.Response[cachev1.CreateEntryResponse], error) {
	h.createCalls++
	if h.createErr != nil {
		return nil, h.createErr
	}
	return connect.NewResponse(&cachev1.CreateEntryResponse{
		EntryId:        "entry-1",
		UploadPartUrls: []string{h.presignedURL},
	}), nil
}

func (h *cacheTestHandler) FinalizeEntry(
	_ context.Context,
	_ *connect.Request[cachev1.FinalizeEntryRequest],
) (*connect.Response[cachev1.FinalizeEntryResponse], error) {
	h.finalizeCall++
	if h.finalizeErr != nil {
		return nil, h.finalizeErr
	}
	return connect.NewResponse(&cachev1.FinalizeEntryResponse{}), nil
}

func newCacheTestServer(t *testing.T, handler *cacheTestHandler) *int {
	t.Helper()
	uploadCalls := 0
	mux := http.NewServeMux()
	path, connectHandler := cachev1connect.NewCacheServiceHandler(handler)
	mux.Handle(path, connectHandler)
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		uploadCalls++
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("ETag", `"test-etag"`)
	})
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	t.Cleanup(server.Close)
	handler.presignedURL = server.URL + "/upload"
	t.Setenv("DEPOT_CACHE_HOST", server.URL)
	return &uploadCalls
}

func TestUploadCacheEntry_FinalizeAlreadyExists(t *testing.T) {
	handler := &cacheTestHandler{
		finalizeErr: connect.NewError(connect.CodeAlreadyExists, errors.New("duplicate entry")),
	}
	uploadCalls := newCacheTestServer(t, handler)

	if err := UploadCacheEntry(context.Background(), "token", "org-1", "key-1", []byte("patch")); err != nil {
		t.Fatalf("UploadCacheEntry returned unexpected error: %v", err)
	}
	if handler.createCalls != 1 {
		t.Fatalf("CreateEntry calls = %d, want 1", handler.createCalls)
	}
	if *uploadCalls != 1 {
		t.Fatalf("upload PUT calls = %d, want 1", *uploadCalls)
	}
	if handler.finalizeCall != 1 {
		t.Fatalf("FinalizeEntry calls = %d, want 1", handler.finalizeCall)
	}
}

func TestUploadCacheEntry_FinalizeOtherError(t *testing.T) {
	handler := &cacheTestHandler{
		finalizeErr: connect.NewError(connect.CodeInternal, errors.New("boom")),
	}
	newCacheTestServer(t, handler)

	err := UploadCacheEntry(context.Background(), "token", "org-1", "key-1", []byte("patch"))
	if err == nil {
		t.Fatal("expected error from FinalizeEntry, got nil")
	}
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("error code = %v, want %v (err: %v)", connect.CodeOf(err), connect.CodeInternal, err)
	}
}

func TestUploadCacheEntry_CreateAlreadyExists(t *testing.T) {
	handler := &cacheTestHandler{
		createErr: connect.NewError(connect.CodeAlreadyExists, errors.New("duplicate entry")),
	}
	uploadCalls := newCacheTestServer(t, handler)

	if err := UploadCacheEntry(context.Background(), "token", "org-1", "key-1", []byte("patch")); err != nil {
		t.Fatalf("UploadCacheEntry returned unexpected error: %v", err)
	}
	if *uploadCalls != 0 {
		t.Fatalf("upload PUT calls = %d, want 0", *uploadCalls)
	}
	if handler.finalizeCall != 0 {
		t.Fatalf("FinalizeEntry calls = %d, want 0", handler.finalizeCall)
	}
}
