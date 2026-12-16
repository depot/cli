package ci

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	civ1 "github.com/depot/cli/pkg/proto/depot/ci/v1"
	"github.com/depot/cli/pkg/proto/depot/ci/v1/civ1connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

type repositoryDispatchService struct {
	civ1connect.UnimplementedCIServiceHandler
	got *civ1.DispatchRepositoryEventRequest
	err error
}

func (s *repositoryDispatchService) DispatchRepositoryEvent(_ context.Context, req *connect.Request[civ1.DispatchRepositoryEventRequest]) (*connect.Response[civ1.DispatchRepositoryEventResponse], error) {
	s.got = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&civ1.DispatchRepositoryEventResponse{OrgId: "org-id", RunId: "run-id"}), nil
}

func TestRepositoryDispatch(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		apiErr  error
		wantErr string
	}{
		{name: "sends event type and payload", payload: `{"x":42,"nested":{"ok":true}}`},
		{name: "invalid JSON is refused before the API", payload: `{"x":`, wantErr: "not valid JSON"},
		{name: "non-object JSON is refused before the API", payload: `[1]`, wantErr: "must be a JSON object"},
		{
			name:    "gate off is named",
			apiErr:  connect.NewError(connect.CodeNotFound, errors.New("Not found")),
			wantErr: "not enabled for this organization",
		},
		{
			name:    "unknown repository keeps the API's words",
			apiErr:  connect.NewError(connect.CodeNotFound, errors.New("Depot Code repository 'my-org/nope' not found.")),
			wantErr: "Depot Code repository 'my-org/nope' not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &repositoryDispatchService{err: tt.apiErr}
			path, handler := civ1connect.NewCIServiceHandler(service)
			mux := http.NewServeMux()
			mux.Handle(path, handler)
			server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
			t.Cleanup(server.Close)
			t.Setenv("DEPOT_API_URL", server.URL)

			args := []string{"--repo", "my-org/my-repo", "--event-type", "hand-test", "--token", "depot_api_token", "--org", "org-id"}
			if tt.payload != "" {
				args = append(args, "--client-payload", tt.payload)
			}
			cmd := NewCmdRepositoryDispatch()
			cmd.SetArgs(args)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SilenceUsage = true
			err := cmd.ExecuteContext(context.Background())

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if tt.apiErr == nil && service.got != nil {
					t.Fatal("API should not be called for an invalid payload")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if service.got.GetRepo() != "my-org/my-repo" || service.got.GetEventType() != "hand-test" {
				t.Fatalf("request = %v", service.got)
			}
			payload := service.got.GetClientPayload().AsMap()
			if payload["x"] != float64(42) || payload["nested"].(map[string]any)["ok"] != true {
				t.Fatalf("client_payload = %v", payload)
			}
		})
	}
}
