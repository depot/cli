package code

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// webhookAPI holds webhooks by repository ID, the organization's own under "", and records what was sent.
type webhookAPI struct {
	codev1beta2connect.UnimplementedWebhookServiceHandler
	hooks   map[string][]*code.Webhook
	secrets map[string]string
	// deliveries is what ListWebhookDeliveries was asked for.
	deliveries *code.ListWebhookDeliveriesRequest
	refusal    connect.Code
}

func newWebhookAPI(t *testing.T) *webhookAPI {
	t.Helper()
	s := &webhookAPI{hooks: map[string][]*code.Webhook{}, secrets: map[string]string{}}
	path, handler := codev1beta2connect.NewWebhookServiceHandler(s, connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if req.Header().Get("Authorization") != "Bearer test-token" || req.Header().Get("X-Depot-Org") != "test-org" {
				t.Error("incorrect auth scope")
			}
			if s.refusal != 0 {
				return nil, connect.NewError(s.refusal, fmt.Errorf("refused"))
			}
			return next(ctx, req)
		}
	})))
	readServer(t).Handle(path, handler)
	return s
}

func (s *webhookAPI) find(repo, id string) (*code.Webhook, error) {
	for _, w := range s.hooks[repo] {
		if w.Id == id {
			return w, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("Webhook not found"))
}

func (s *webhookAPI) ListWebhooks(_ context.Context, r *connect.Request[code.ListWebhooksRequest]) (*connect.Response[code.ListWebhooksResponse], error) {
	return connect.NewResponse(&code.ListWebhooksResponse{Webhooks: s.hooks[r.Msg.RepositoryId]}), nil
}

func (s *webhookAPI) GetWebhook(_ context.Context, r *connect.Request[code.GetWebhookRequest]) (*connect.Response[code.GetWebhookResponse], error) {
	w, err := s.find(r.Msg.RepositoryId, r.Msg.WebhookId)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&code.GetWebhookResponse{Webhook: w}), nil
}

func (s *webhookAPI) CreateWebhook(_ context.Context, r *connect.Request[code.CreateWebhookRequest]) (*connect.Response[code.CreateWebhookResponse], error) {
	m := r.Msg
	w := &code.Webhook{Id: fmt.Sprintf("hook_%d", len(s.hooks[m.RepositoryId])+1), RepositoryId: m.RepositoryId, Url: m.Url, Events: m.Events, Active: m.Active == nil || *m.Active, HasSecret: m.Secret != ""}
	if len(w.Events) == 0 {
		w.Events = []string{"push"}
	}
	s.secrets[w.Id] = m.Secret
	s.hooks[m.RepositoryId] = append(s.hooks[m.RepositoryId], w)
	return connect.NewResponse(&code.CreateWebhookResponse{Webhook: w}), nil
}

func (s *webhookAPI) UpdateWebhook(_ context.Context, r *connect.Request[code.UpdateWebhookRequest]) (*connect.Response[code.UpdateWebhookResponse], error) {
	m := r.Msg
	w, err := s.find(m.RepositoryId, m.WebhookId)
	if err != nil {
		return nil, err
	}
	if m.Url != nil {
		w.Url = *m.Url
	}
	if m.Secret != nil {
		s.secrets[w.Id], w.HasSecret = *m.Secret, *m.Secret != ""
	}
	if m.Events != nil {
		w.Events = m.Events.Names
	}
	if m.Active != nil {
		w.Active = *m.Active
	}
	return connect.NewResponse(&code.UpdateWebhookResponse{Webhook: w}), nil
}

func (s *webhookAPI) DeleteWebhook(_ context.Context, r *connect.Request[code.DeleteWebhookRequest]) (*connect.Response[code.DeleteWebhookResponse], error) {
	if _, err := s.find(r.Msg.RepositoryId, r.Msg.WebhookId); err != nil {
		return nil, err
	}
	s.hooks[r.Msg.RepositoryId] = slices.DeleteFunc(s.hooks[r.Msg.RepositoryId], func(w *code.Webhook) bool { return w.Id == r.Msg.WebhookId })
	return connect.NewResponse(&code.DeleteWebhookResponse{}), nil
}

func (s *webhookAPI) ListWebhookEvents(context.Context, *connect.Request[code.ListWebhookEventsRequest]) (*connect.Response[code.ListWebhookEventsResponse], error) {
	return connect.NewResponse(&code.ListWebhookEventsResponse{Events: []*code.WebhookEvent{{Name: "push"}, {Name: "merge_request"}}}), nil
}

func (s *webhookAPI) PingWebhook(_ context.Context, r *connect.Request[code.PingWebhookRequest]) (*connect.Response[code.PingWebhookResponse], error) {
	if _, err := s.find(r.Msg.RepositoryId, r.Msg.WebhookId); err != nil {
		return nil, err
	}
	return connect.NewResponse(&code.PingWebhookResponse{DeliveryId: "dlv_ping"}), nil
}

func (s *webhookAPI) ListWebhookDeliveries(_ context.Context, r *connect.Request[code.ListWebhookDeliveriesRequest]) (*connect.Response[code.ListWebhookDeliveriesResponse], error) {
	s.deliveries = r.Msg
	return connect.NewResponse(&code.ListWebhookDeliveriesResponse{NextPageToken: "next", Deliveries: []*code.WebhookDelivery{
		{DeliveryId: "dlv_1", Attempt: 2, Event: "merge_request", Action: "opened", DurationMs: 120, Redelivery: true, Retry: code.WebhookDelivery_RETRY_EXHAUSTED,
			Outcome: &code.WebhookDeliveryOutcome{StatusCode: 502, FailureReason: "http_5xx"}},
	}}), nil
}

func (s *webhookAPI) GetWebhookDelivery(_ context.Context, r *connect.Request[code.GetWebhookDeliveryRequest]) (*connect.Response[code.GetWebhookDeliveryResponse], error) {
	if r.Msg.WebhookId != "hook_1" || r.Msg.DeliveryId != "dlv_1" || r.Msg.GetAttempt() != 1 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("Delivery not found"))
	}
	return connect.NewResponse(&code.GetWebhookDeliveryResponse{
		Delivery:        &code.WebhookDelivery{DeliveryId: "dlv_1", Attempt: 1, Event: "push", RepositoryId: "repo1", Outcome: &code.WebhookDeliveryOutcome{Succeeded: true, StatusCode: 200}},
		RequestHeaders:  map[string]string{"X-GitHub-Event": "push", "Content-Type": "application/json"},
		RequestBody:     "{\n  \"ref\": \"refs/heads/main\"\n}",
		ResponseHeaders: map[string]string{"Server": "test"},
		ResponseBody:    "ok\x1b[31m",
	}), nil
}

func (s *webhookAPI) RedeliverWebhookDelivery(_ context.Context, r *connect.Request[code.RedeliverWebhookDeliveryRequest]) (*connect.Response[code.RedeliverWebhookDeliveryResponse], error) {
	return connect.NewResponse(&code.RedeliverWebhookDeliveryResponse{DeliveryId: r.Msg.DeliveryId, Attempt: 3}), nil
}

func webhook(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return execute(t, append(append([]string{"webhook"}, args...), "--org", "test-org", "--token", "test-token")...)
}

// withStdin runs fn with standard input reading text, as a pipe would give it.
func withStdin(t *testing.T, text string, fn func()) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	terminal := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = terminal }()
	fn()
}

func TestWebhookCreateEditAndDeleteKeepTheSecretOutOfOutput(t *testing.T) {
	s := newWebhookAPI(t)
	var out string
	var err error
	withStdin(t, "s3cret\n", func() {
		out, err = webhook(t, "create", "--repo", "repo1", "--url", "https://example.com/hook", "--event", "push", "--event", "merge_request", "--secret-stdin")
	})
	if err != nil || !strings.HasPrefix(out, "Created webhook hook_1\nWebhook hook_1\nURL: https://example.com/hook\nRepository: repo1\nEvents: push, merge_request\nStatus: active\nSecret: set\n") {
		t.Fatalf("create: %q %v", out, err)
	}
	if s.secrets["hook_1"] != "s3cret" || strings.Contains(out, "s3cret") {
		t.Fatalf("secret sent %q, printed in %q", s.secrets["hook_1"], out)
	}
	// With no --event, the API's default of push applies.
	if _, err := webhook(t, "create", "--repo", "repo1", "--url", "https://example.com/other", "--active=false"); err != nil || s.hooks["repo1"][1].Active || !slices.Equal(s.hooks["repo1"][1].Events, []string{"push"}) {
		t.Fatalf("create with defaults: %v %v", err, s.hooks["repo1"][1])
	}
	if out, err = webhook(t, "list", "--repo", "repo1"); err != nil || out != "hook_1\tactive\tno deliveries\tpush, merge_request\thttps://example.com/hook\nhook_2\tinactive\tno deliveries\tpush\thttps://example.com/other\n" {
		t.Fatalf("list: %q %v", out, err)
	}
	// An app's own webhook has no URL or events to show; the app is named instead.
	s.hooks["repo1"] = append(s.hooks["repo1"], &code.Webhook{Id: "hook_app", Active: true, ManagedBy: &code.WebhookApp{Id: "app1", Name: "Bot", Own: true}})
	if out, err = webhook(t, "view", "hook_app", "--repo", "repo1"); err != nil || !strings.Contains(out, "Managed by app Bot (app1): the app's own webhook, set by its registration\n") {
		t.Fatalf("view app webhook: %q %v", out, err)
	}
	s.hooks["repo1"] = s.hooks["repo1"][:2]

	// An edit changes only what it names.
	if out, err = webhook(t, "edit", "hook_1", "--repo", "repo1", "--all-events", "--active=false", "--remove-secret"); err != nil ||
		!strings.Contains(out, "URL: https://example.com/hook\nRepository: repo1\nEvents: *\nStatus: inactive\nSecret: none\n") || s.secrets["hook_1"] != "" {
		t.Fatalf("edit: %q %v", out, err)
	}
	for _, flags := range [][]string{nil, {"--remove-secret=false"}, {"--secret-stdin=false"}} {
		if _, err = webhook(t, append([]string{"edit", "hook_1", "--repo", "repo1"}, flags...)...); err == nil || !strings.Contains(err.Error(), "nothing to change") {
			t.Fatalf("empty edit %v: %v", flags, err)
		}
	}
	// --all-events=false alone names no events, so it must not clear them.
	if _, err = webhook(t, "edit", "hook_1", "--repo", "repo1", "--all-events=false"); err == nil || !slices.Equal(s.hooks["repo1"][0].Events, []string{"*"}) {
		t.Fatalf("--all-events=false: %v %v", err, s.hooks["repo1"][0].Events)
	}
	// A bare --active switches the webhook back on; leaving it out keeps the current state.
	if out, err = webhook(t, "edit", "hook_1", "--repo", "repo1", "--active"); err != nil || !s.hooks["repo1"][0].Active {
		t.Fatalf("--active: %q %v", out, err)
	}
	if _, err = webhook(t, "edit", "hook_1", "--repo", "repo1", "--url", "https://example.com/moved"); err != nil || !s.hooks["repo1"][0].Active {
		t.Fatalf("edit without --active changed it: %v", err)
	}
	out, err = webhook(t, "view", "hook_1", "--repo", "repo1", "--output", "json")
	viewed := &code.GetWebhookResponse{}
	if err != nil || protojson.Unmarshal([]byte(out), viewed) != nil || !slices.Equal(viewed.Webhook.GetEvents(), []string{"*"}) {
		t.Fatalf("view json: %q %v", out, err)
	}
	if out, err = webhook(t, "delete", "hook_1", "--repo", "repo1"); err != nil || out != "Deleted webhook hook_1\n" || len(s.hooks["repo1"]) != 1 {
		t.Fatalf("delete: %q %v", out, err)
	}
	if _, err = webhook(t, "view", "hook_1", "--repo", "repo1"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("view deleted: %v", err)
	}
}

func TestWebhookOrganizationWebhooksSendNoRepository(t *testing.T) {
	s := newWebhookAPI(t)
	if _, err := webhook(t, "create", "--org-webhook", "--url", "https://example.com/org"); err != nil || len(s.hooks[""]) != 1 {
		t.Fatalf("create: %v %v", err, s.hooks)
	}
	out, err := webhook(t, "ping", "hook_1", "--org-webhook")
	if err != nil || out != "Sent a ping to webhook hook_1 as delivery dlv_ping\nSee how it went: depot code webhook delivery dlv_ping --webhook hook_1 --org-webhook --org test-org\n" {
		t.Fatalf("ping: %q %v", out, err)
	}
	if out, err = webhook(t, "events", "--org-webhook"); err != nil || out != "push\nmerge_request\n" {
		t.Fatalf("events: %q %v", out, err)
	}
	if _, err = webhook(t, "list", "--org-webhook", "--repo", "repo1"); err == nil || !strings.Contains(err.Error(), "none of the others can be") {
		t.Fatalf("--repo with --org-webhook: %v", err)
	}
}

func TestWebhookDeliveriesFilterPageShowAndRedeliver(t *testing.T) {
	s := newWebhookAPI(t)
	out, err := webhook(t, "deliveries", "hook_1", "--repo", "repo1", "--failed", "--limit", "10", "--page-token", "tok")
	if err != nil || out != "dlv_1\t#2\tmerge_request.opened\tfailed (502, http_5xx)\t120ms\t-\tredelivery\tno retries left\n" {
		t.Fatalf("deliveries: %q %v", out, err)
	}
	if want := (&code.ListWebhookDeliveriesRequest{RepositoryId: "repo1", WebhookId: "hook_1", PageSize: 10, PageToken: "tok", Succeeded: proto.Bool(false)}); !proto.Equal(s.deliveries, want) {
		t.Fatalf("sent %v, want %v", s.deliveries, want)
	}
	if _, err = webhook(t, "deliveries", "hook_1", "--repo", "repo1"); err != nil || s.deliveries.Succeeded != nil {
		t.Fatalf("unfiltered: %v %v", err, s.deliveries)
	}
	if _, err = webhook(t, "deliveries", "hook_1", "--repo", "repo1", "--failed", "--succeeded"); err == nil {
		t.Fatal("--failed with --succeeded was accepted")
	}

	out, err = webhook(t, "delivery", "dlv_1", "--webhook", "hook_1", "--attempt", "1", "--repo", "repo1")
	want := "Delivery dlv_1, attempt 1\nEvent: push\nRepository: repo1\nOutcome: succeeded (200)\nDuration: 0ms\nDelivered: -\n\n" +
		"Request headers:\n  Content-Type: application/json\n  X-GitHub-Event: push\n\nRequest body:\n{\n  \"ref\": \"refs/heads/main\"\n}\n\n" +
		"Response headers:\n  Server: test\n\nResponse body:\nok [31m\n"
	if err != nil || out != want {
		t.Fatalf("delivery:\n%q %v\nwant:\n%q", out, err, want)
	}
	// JSON is the API's response, bodies exactly as sent.
	out, err = webhook(t, "delivery", "dlv_1", "--webhook", "hook_1", "--attempt", "1", "--repo", "repo1", "--output", "json")
	detail := &code.GetWebhookDeliveryResponse{}
	if err != nil || protojson.Unmarshal([]byte(out), detail) != nil || detail.RequestBody != "{\n  \"ref\": \"refs/heads/main\"\n}" ||
		detail.RequestHeaders["X-GitHub-Event"] != "push" || detail.ResponseBody != "ok\x1b[31m" {
		t.Fatalf("delivery json: %q %v", out, err)
	}
	if out, err = webhook(t, "redeliver", "dlv_1", "--webhook", "hook_1", "--repo", "repo1"); err != nil || out != "Redelivering dlv_1 to webhook hook_1 as attempt 3\n" {
		t.Fatalf("redeliver: %q %v", out, err)
	}
}

func TestWebhookRefusalsAndAnOrganizationWithoutWebhooks(t *testing.T) {
	s := newWebhookAPI(t)
	for _, refusal := range []connect.Code{connect.CodePermissionDenied, connect.CodeUnimplemented} {
		s.refusal = refusal
		out, err := webhook(t, "list", "--repo", "repo1")
		named := err != nil && strings.Contains(err.Error(), "webhooks are not available to this organization")
		if connect.CodeOf(err) != refusal || out != "" || named != (refusal == connect.CodeUnimplemented) {
			t.Errorf("%s: %q %v", refusal, out, err)
		}
	}
}
