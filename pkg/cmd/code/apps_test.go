package code

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/HugoSmits86/nativewebp"
	apps "github.com/depot/cli/pkg/proto/depot/code/apps/v1beta1"
	"github.com/depot/cli/pkg/proto/depot/code/apps/v1beta1/appsv1beta1connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// appsAPI is an app runtime service holding one organization's apps. Its secrets are fakes.
type appsAPI struct {
	appsv1beta1connect.UnimplementedAppRuntimeServiceHandler
	apps    map[string]*apps.GetAppResponse
	deleted []string
	// installed is an app some organization still has installed: the API refuses to delete it.
	installed string
	details   *apps.UpdateAppRequest
	tokens    []string
	refusal   connect.Code
	noGetApp  bool
}

func (s *appsAPI) called(header http.Header) error {
	s.tokens = append(s.tokens, header.Get("Authorization"))
	if s.refusal != 0 {
		return connect.NewError(s.refusal, nil)
	}
	return nil
}

func (s *appsAPI) RegisterApp(_ context.Context, r *connect.Request[apps.RegisterAppRequest]) (*connect.Response[apps.RegisterAppResponse], error) {
	if err := s.called(r.Header()); err != nil {
		return nil, err
	}
	if _, taken := s.apps[r.Msg.Id]; taken {
		return nil, connect.NewError(connect.CodeAlreadyExists, nil)
	}
	s.apps[r.Msg.Id] = &apps.GetAppResponse{
		Id: r.Msg.Id, Name: r.Msg.Name, Visibility: r.Msg.Visibility, Website: r.Msg.Website, SetupUrl: r.Msg.SetupUrl,
		WebhookUrl: r.Msg.WebhookUrl, Permissions: r.Msg.Permissions, Events: r.Msg.Events, Icon: r.Msg.Icon, ManifestVersion: 1,
	}
	return connect.NewResponse(&apps.RegisterAppResponse{AppId: r.Msg.Id, ClientSecret: "fake-client-secret", WebhookSecret: "fake-webhook-secret"}), nil
}

func (s *appsAPI) GetApp(_ context.Context, r *connect.Request[apps.GetAppRequest]) (*connect.Response[apps.GetAppResponse], error) {
	if s.noGetApp {
		return nil, connect.NewError(connect.CodeUnimplemented, nil)
	}
	if err := s.called(r.Header()); err != nil {
		return nil, err
	}
	app, ok := s.apps[r.Msg.AppId]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(app), nil
}

func (s *appsAPI) UpdateApp(_ context.Context, r *connect.Request[apps.UpdateAppRequest]) (*connect.Response[apps.UpdateAppResponse], error) {
	if err := s.called(r.Header()); err != nil {
		return nil, err
	}
	s.details = r.Msg
	s.apps[r.Msg.AppId].Name = r.Msg.Name
	return connect.NewResponse(&apps.UpdateAppResponse{}), nil
}

func (s *appsAPI) DeleteApp(_ context.Context, r *connect.Request[apps.DeleteAppRequest]) (*connect.Response[apps.DeleteAppResponse], error) {
	if err := s.called(r.Header()); err != nil {
		return nil, err
	}
	if _, ok := s.apps[r.Msg.AppId]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	if s.installed == r.Msg.AppId {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("This app still has 1 installation. Uninstall it everywhere, then delete it."))
	}
	delete(s.apps, r.Msg.AppId)
	s.deleted = append(s.deleted, r.Msg.AppId)
	return connect.NewResponse(&apps.DeleteAppResponse{}), nil
}

// UpdateAppManifest makes a new version as the API does: when a permission is added or a URL changes.
func (s *appsAPI) UpdateAppManifest(_ context.Context, r *connect.Request[apps.UpdateAppManifestRequest]) (*connect.Response[apps.UpdateAppManifestResponse], error) {
	if err := s.called(r.Header()); err != nil {
		return nil, err
	}
	app := s.apps[r.Msg.AppId]
	held := strings.Join(app.Permissions, ",")
	for _, permission := range r.Msg.Permissions {
		if !strings.Contains(held, permission) || app.SetupUrl != r.Msg.SetupUrl || app.WebhookUrl != r.Msg.WebhookUrl {
			app.ManifestVersion++
			break
		}
	}
	app.Permissions, app.Events, app.SetupUrl, app.WebhookUrl = r.Msg.Permissions, r.Msg.Events, r.Msg.SetupUrl, r.Msg.WebhookUrl
	return connect.NewResponse(&apps.UpdateAppManifestResponse{ManifestVersion: app.ManifestVersion}), nil
}

const appYAML = `id: title-check
name: Title check
visibility: private
website: https://example.com
setup_url: https://example.com/depot/setup
webhook_url: https://example.com/depot/webhooks
permissions: [metadata:read, merge_requests:read]
events: [merge_request]
`

// stdin is what the person types at a prompt.
var stdin string

func appsHarness(t *testing.T) (*appsAPI, func(yaml string, args ...string) (string, error)) {
	t.Helper()
	stdin = ""
	service := &appsAPI{apps: map[string]*apps.GetAppResponse{}}
	mux := http.NewServeMux()
	mux.Handle(appsv1beta1connect.NewAppRuntimeServiceHandler(service))
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	t.Cleanup(server.Close)
	t.Setenv("DEPOT_API_URL", server.URL)
	dir := t.TempDir()
	return service, func(yaml string, args ...string) (string, error) {
		file := filepath.Join(dir, "app.yaml")
		if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := NewCmdCode()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		tail := []string{"--org", "test-org", "--token", "test-token"}
		if len(args) > 0 && args[0] != "delete" {
			tail = append(tail, "--file", file)
		}
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs(append(append([]string{"apps"}, args...), tail...))
		err := cmd.Execute()
		return out.String(), err
	}
}

func TestAppsRegisterPrintsCredentialsOnceAndTheInstallLink(t *testing.T) {
	service, run := appsHarness(t)
	out, err := run(appYAML, "register")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Registered app title-check in organization test-org",
		"Client secret:  fake-client-secret",
		"Webhook secret: fake-webhook-secret",
		"shown only now",
		"Install link: https://depot.dev/orgs/_/code/apps/title-check/install",
		"not installed yet",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := service.tokens; len(got) != 1 || got[0] != "Bearer test-token" {
		t.Errorf("calls were made as %v", got)
	}
	sent := service.apps["title-check"]
	if sent.Name != "Title check" || sent.SetupUrl != "https://example.com/depot/setup" || strings.Join(sent.Permissions, ",") != "metadata:read,merge_requests:read" || strings.Join(sent.Events, ",") != "merge_request" {
		t.Errorf("registered %v", sent)
	}

	out, err = run(strings.Replace(appYAML, "title-check", "second", 1), "register", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var printed map[string]string
	if err := json.Unmarshal([]byte(out), &printed); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if printed["appId"] != "second" || printed["clientSecret"] != "fake-client-secret" || printed["webhookSecret"] != "fake-webhook-secret" || printed["installUrl"] != "https://depot.dev/orgs/_/code/apps/second/install" {
		t.Errorf("json output %v", printed)
	}

	if _, err = run(appYAML, "register"); err == nil || !strings.Contains(err.Error(), "depot code apps update") {
		t.Errorf("a taken app ID should point at update, got %v", err)
	}
}

func TestAppsUpdateSaysWhenOwnersMustAcceptAndNeverPrintsCredentials(t *testing.T) {
	service, run := appsHarness(t)
	if _, err := run(appYAML, "register"); err != nil {
		t.Fatal(err)
	}

	out, err := run(strings.Replace(appYAML, "Title check", "Title checker", 1), "update")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Manifest version: 1 (unchanged). This update adds nothing for owners to accept.") {
		t.Errorf("an unchanged manifest should need no consent:\n%s", out)
	}
	if service.apps["title-check"].Name != "Title checker" || service.details.Icon != nil {
		t.Errorf("details sent %v; an icon left out of the file must stay unset", service.details)
	}

	grown := strings.Replace(appYAML, "merge_requests:read]", "merge_requests:read, checks:write]\nicon: \"\"", 1)
	out, err = run(grown, "update")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Manifest version: 1 -> 2. A permission was added or a URL changed.",
		"keeps what its owner accepted until an owner of its organization accepts the change",
		"https://depot.dev/orgs/_/code/apps/title-check",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret") {
		t.Errorf("update printed a credential:\n%s", out)
	}
	if service.details.Icon == nil || len(service.details.Icon) != 0 {
		t.Errorf("icon: \"\" must send empty bytes to remove the icon, sent %v", service.details.Icon)
	}

	out, err = run(strings.Replace(grown, "depot/setup", "depot/setup2", 1), "update", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var printed struct {
		ManifestVersion, PreviousManifestVersion int32
		ConsentRequired                          bool
		AppURL                                   string `json:"appUrl"`
	}
	if err := json.Unmarshal([]byte(out), &printed); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if printed.ManifestVersion != 3 || printed.PreviousManifestVersion != 2 || !printed.ConsentRequired || printed.AppURL == "" {
		t.Errorf("json output %+v", printed)
	}

	// An API from before GetApp still takes the update, and the CLI still says consent may be needed.
	service.noGetApp = true
	out, err = run(grown, "update")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "If this added a permission or changed a URL") {
		t.Errorf("without a version to compare, the output should still name consent:\n%s", out)
	}
	service.noGetApp = false

	if _, err = run(strings.Replace(appYAML, "title-check", "unknown", 1), "update"); err == nil || !strings.Contains(err.Error(), "depot code apps register") {
		t.Errorf("an unregistered app should point at register, got %v", err)
	}
}

func TestAppsRefusalsNameWhoMayCall(t *testing.T) {
	service, run := appsHarness(t)
	for code, want := range map[connect.Code]string{
		connect.CodeUnauthenticated:  "Organization tokens and CI tokens are refused",
		connect.CodePermissionDenied: "Only an owner of organization test-org",
		connect.CodeInvalidArgument:  "Check the file",
		connect.CodeNotFound:         "Apps are not available to organization test-org",
	} {
		service.refusal = code
		if _, err := run(appYAML, "register"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: error should say %q, got %v", code, want, err)
		}
	}
}

func TestAppFileIsCheckedBeforeAnyCall(t *testing.T) {
	service, run := appsHarness(t)
	dir := t.TempDir()
	riff := func(size int) []byte {
		file := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, size-16)...)
		binary.LittleEndian.PutUint32(file[4:8], uint32(size-8))
		return file
	}
	webp := riff(32)
	for name, content := range map[string][]byte{"icon.webp": webp, "icon.png": []byte("\x89PNG\r\n\x1a\n0000000000000000"), "big.webp": riff(maxAppIconBytes + 1), "cut.webp": riff(64)[:40]} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for yaml, want := range map[string]string{
		"": "is empty",
		strings.Replace(appYAML, "id: title-check\n", "", 1):                      "id is required",
		strings.Replace(appYAML, "private", "internal", 1):                        "visibility must be private or public",
		strings.Replace(appYAML, "[metadata:read, merge_requests:read]", "[]", 1): "at least one permission",
		appYAML + "client_secret: nope\n":                                         "field client_secret not found",
		appYAML + "icon: " + filepath.Join(dir, "icon.png") + "\n":                "is not a PNG, JPEG or WebP image",
		appYAML + "icon: " + filepath.Join(dir, "big.webp") + "\n":                "can be at most 65535 bytes",
		appYAML + "icon: " + filepath.Join(dir, "cut.webp") + "\n":                "is not a PNG, JPEG or WebP image",
		appYAML + "icon: " + filepath.Join(dir, "missing.webp") + "\n":            "no such file",
		appYAML + "---\nid: second\n":                                             "one YAML document",
	} {
		for _, verb := range []string{"register", "update"} {
			if _, err := run(yaml, verb); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s of %q: error should say %q, got %v", verb, yaml, want, err)
			}
		}
	}
	if len(service.tokens) != 0 {
		t.Errorf("a bad file reached the API %d times", len(service.tokens))
	}
	if _, err := run(appYAML+"icon: "+filepath.Join(dir, "icon.webp")+"\n", "register"); err != nil {
		t.Fatal(err)
	}
	if got := service.apps["title-check"].Icon; !bytes.Equal(got, webp) {
		t.Errorf("icon sent as %d bytes, want the file's %d", len(got), len(webp))
	}
}

func TestAppsDeleteAsksFirstAndSaysWhyAnInstalledAppStays(t *testing.T) {
	service, run := appsHarness(t)
	if _, err := run(appYAML, "register"); err != nil {
		t.Fatal(err)
	}

	out, err := run("", "delete", "title-check")
	if err == nil || !strings.Contains(err.Error(), "was not deleted") || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("with nothing typed the app must stay, got %v", err)
	}
	if !strings.Contains(out, "Delete app Title check (title-check, private) in organization test-org?") {
		t.Errorf("the prompt should name the app:\n%s", out)
	}
	stdin = "other-app\n"
	if _, err = run("", "delete", "title-check"); err == nil || len(service.deleted) != 0 {
		t.Errorf("a different ID typed must not delete, got %v, deleted %v", err, service.deleted)
	}

	service.installed = "title-check"
	_, err = run("", "delete", "title-check", "--yes")
	for _, want := range []string{"still has 1 installation", "was not deleted", "uninstalls it on the app's page", "https://depot.dev/orgs/_/code/apps/title-check"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("an installed app's refusal should say %q, got %v", want, err)
		}
	}
	service.installed = ""

	stdin = "title-check\n"
	out, err = run("", "delete", "title-check")
	if err != nil || !strings.Contains(out, "Deleted app title-check in organization test-org") || len(service.deleted) != 1 {
		t.Errorf("typing the ID should delete: %v\n%s", err, out)
	}
	if _, err = run("", "delete", "title-check", "--yes"); err == nil || !strings.Contains(err.Error(), "has no app title-check") || strings.Contains(err.Error(), "apps register") {
		t.Errorf("a deleted app should read as not found, got %v", err)
	}

	// An API from before GetApp and DeleteApp: the command says where to delete instead.
	service.noGetApp = true
	if _, err = run("", "delete", "title-check", "--yes"); err == nil || !strings.Contains(err.Error(), "Your apps in the Depot dashboard") {
		t.Errorf("an older API should point at the dashboard, got %v", err)
	}
}

func TestAppIconPNGAndJPEGAreConvertedToWebPThatFits(t *testing.T) {
	service, run := appsHarness(t)
	dir := t.TempDir()
	flat := image.NewNRGBA(image.Rect(0, 0, 600, 400))
	for i := range flat.Pix {
		flat.Pix[i] = 200
	}
	noise := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	random := rand.New(rand.NewSource(1))
	for y := 0; y < 512; y++ {
		for x := 0; x < 512; x++ {
			noise.SetNRGBA(x, y, color.NRGBA{uint8(random.Intn(256)), uint8(random.Intn(256)), uint8(random.Intn(256)), 255})
		}
	}
	small := image.NewNRGBA(image.Rect(0, 0, 40, 40))
	write := func(name string, encode func(*os.File) error) string {
		file, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := encode(file); err != nil {
			t.Fatal(err)
		}
		return file.Name()
	}
	for name, want := range map[string]int{
		write("flat.png", func(f *os.File) error { return png.Encode(f, flat) }):       256,
		write("flat.jpg", func(f *os.File) error { return jpeg.Encode(f, flat, nil) }): 256,
		write("small.png", func(f *os.File) error { return png.Encode(f, small) }):     40,
		write("noise.png", func(f *os.File) error { return png.Encode(f, noise) }):     128,
	} {
		delete(service.apps, "title-check")
		if _, err := run(appYAML+"icon: "+name+"\n", "register"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sent := service.apps["title-check"].Icon
		if !isWebP(sent) || len(sent) > maxAppIconBytes {
			t.Fatalf("%s: sent %d bytes, WebP %v", name, len(sent), isWebP(sent))
		}
		decoded, err := nativewebp.Decode(bytes.NewReader(sent))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := decoded.Bounds(); got.Dx() != want || got.Dy() != want {
			t.Errorf("%s: sent %dx%d, want a %d pixel square", name, got.Dx(), got.Dy(), want)
		}
	}
}
