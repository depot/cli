package push

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/pkg/reference"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	testManifest    = `{"schemaVersion":2}`
	blobUnknownBody = `{"errors":[{"code":"MANIFEST_BLOB_UNKNOWN","message":"blob unknown to registry","detail":"sha256:abc"}]}`
	invalidBody     = `{"errors":[{"code":"MANIFEST_INVALID","message":"not MANIFEST_BLOB_UNKNOWN"}]}`
)

// startRegistry serves handler as a registry and returns a refspec for a
// repository in it and the number of manifest PUTs received.
func startRegistry(t *testing.T, handler func(w http.ResponseWriter, attempt int)) (reference.Spec, *int) {
	t.Helper()

	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodPut || r.URL.Path != "/v2/org/app/manifests/latest" {
			t.Errorf("request = %s %s, want PUT /v2/org/app/manifests/latest", r.Method, r.URL.Path)
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != testManifest {
			t.Errorf("attempt %d body = %q, %v, want the full manifest", requests, body, err)
		}
		handler(w, requests)
	}))
	t.Cleanup(server.Close)

	transport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = transport })

	return reference.Spec{Locator: strings.TrimPrefix(server.URL, "https://") + "/org/app"}, &requests
}

func setRetryDelays(t *testing.T, delays ...time.Duration) {
	t.Helper()
	original := manifestRetryDelays
	manifestRetryDelays = delays
	t.Cleanup(func() { manifestRetryDelays = original })
}

func pushTestManifest(ctx context.Context, refspec reference.Spec) error {
	token := &Token{Scheme: "Bearer", Token: "token"}
	manifest := ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageManifest}
	return PushManifest(ctx, token, refspec, "latest", manifest, []byte(testManifest))
}

func respond(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestPushManifestRetriesBlobUnknown(t *testing.T) {
	setRetryDelays(t, time.Millisecond, time.Millisecond, time.Millisecond)
	refspec, requests := startRegistry(t, func(w http.ResponseWriter, attempt int) {
		if attempt < 3 {
			respond(w, http.StatusBadRequest, blobUnknownBody)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	if err := pushTestManifest(context.Background(), refspec); err != nil {
		t.Fatalf("PushManifest() error = %v", err)
	}
	if *requests != 3 {
		t.Fatalf("requests = %d, want 3", *requests)
	}
}

func TestPushManifestReturnsRegistryErrorWhenAttemptsRunOut(t *testing.T) {
	setRetryDelays(t, time.Millisecond, time.Millisecond, time.Millisecond)
	refspec, requests := startRegistry(t, func(w http.ResponseWriter, _ int) {
		respond(w, http.StatusBadRequest, blobUnknownBody)
	})

	err := pushTestManifest(context.Background(), refspec)
	want := "unexpected status code: 400 Bad Request " + blobUnknownBody
	if err == nil || err.Error() != want {
		t.Fatalf("PushManifest() error = %v, want %s", err, want)
	}
	if *requests != 4 {
		t.Fatalf("requests = %d, want 4", *requests)
	}
}

func TestPushManifestDoesNotRetryOtherErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"another 400", http.StatusBadRequest, invalidBody, "unexpected status code: 400 Bad Request " + invalidBody},
		{"400 that is not JSON", http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "unexpected status code: 400 Bad Request MANIFEST_BLOB_UNKNOWN"},
		{"blob unknown with another status", http.StatusNotFound, blobUnknownBody, "unexpected status code: 404 Not Found " + blobUnknownBody},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setRetryDelays(t, time.Millisecond)
			refspec, requests := startRegistry(t, func(w http.ResponseWriter, _ int) {
				respond(w, tt.status, tt.body)
			})

			err := pushTestManifest(context.Background(), refspec)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("PushManifest() error = %v, want %s", err, tt.want)
			}
			if *requests != 1 {
				t.Fatalf("requests = %d, want 1", *requests)
			}
		})
	}
}

func TestPushManifestStopsWaitingWhenContextIsCancelled(t *testing.T) {
	setRetryDelays(t, time.Minute)
	refspec, requests := startRegistry(t, func(w http.ResponseWriter, _ int) {
		respond(w, http.StatusBadRequest, blobUnknownBody)
	})

	// Cancel once the rejection has been read, so that the wait is interrupted
	// and not the request.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	http.DefaultTransport = cancelOnBodyClose{http.DefaultTransport, cancel}

	start := time.Now()
	err := pushTestManifest(ctx, refspec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("PushManifest() error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("PushManifest() took %s, want it to stop waiting", elapsed)
	}
	if *requests != 1 {
		t.Fatalf("requests = %d, want 1", *requests)
	}
}

type cancelOnBodyClose struct {
	http.RoundTripper
	cancel context.CancelFunc
}

func (c cancelOnBodyClose) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.RoundTripper.RoundTrip(r)
	if err == nil {
		res.Body = cancelBody{res.Body, c.cancel}
	}
	return res, err
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
