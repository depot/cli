package registry

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/depot/cli/pkg/proto/depot/registry/v1beta1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestSharedUpstreamOperations(t *testing.T) {
	for _, tc := range []struct {
		name, method    string
		args            []string
		input, response proto.Message
	}{
		{"list", "ListUpstreamRegistries", []string{"upstream", "list"}, &v1.ListUpstreamRegistriesRequest{}, &v1.ListUpstreamRegistriesResponse{UpstreamRegistries: []*v1.UpstreamRegistry{{Id: "up-1", Name: "dockerhub", HasPassword: true}}}},
		{"list alias", "ListUpstreamRegistries", []string{"upstreams", "list"}, &v1.ListUpstreamRegistriesRequest{}, &v1.ListUpstreamRegistriesResponse{}},
		{"create basic", "CreateUpstreamRegistry", []string{"upstream", "create", "dockerhub", "--url", "registry-1.docker.io", "--username", "robot", "--password-stdin"}, &v1.CreateUpstreamRegistryRequest{Name: "dockerhub", UpstreamUrl: "https://registry-1.docker.io", Username: "robot", Password: "stdin-secret", AuthType: v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC}, &v1.CreateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "up-1", Name: "dockerhub", HasPassword: true}}},
		{"create anonymous", "CreateUpstreamRegistry", []string{"upstream", "create", "ghcr", "--url", "https://ghcr.io"}, &v1.CreateUpstreamRegistryRequest{Name: "ghcr", UpstreamUrl: "https://ghcr.io", AuthType: v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC}, &v1.CreateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "up-1"}}},
		{"create ECR", "CreateUpstreamRegistry", []string{"upstream", "create", "ecr", "--url", "https://123456789012.dkr.ecr.us-east-1.amazonaws.com", "--auth-type", "ecr", "--role-arn", "arn:aws:iam::123456789012:role/test"}, &v1.CreateUpstreamRegistryRequest{Name: "ecr", UpstreamUrl: "https://123456789012.dkr.ecr.us-east-1.amazonaws.com", AuthType: v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_ECR, RoleArn: proto.String("arn:aws:iam::123456789012:role/test")}, &v1.CreateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "up-1"}}},
		{"update preserves omitted password", "UpdateUpstreamRegistry", []string{"upstream", "update", "up-1", "--username", "new-user"}, &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: "up-1", Username: proto.String("new-user")}, &v1.UpdateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "up-1", HasPassword: true}}},
		{"update password", "UpdateUpstreamRegistry", []string{"upstream", "update", "up-1", "--password-stdin"}, &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: "up-1", Password: proto.String("stdin-secret")}, &v1.UpdateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "up-1", HasPassword: true}}},
		{"update URL", "UpdateUpstreamRegistry", []string{"upstream", "update", "up-1", "--url", "registry.example"}, &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: "up-1", UpstreamUrl: proto.String("https://registry.example")}, &v1.UpdateUpstreamRegistryResponse{}},
		{"delete", "DeleteUpstreamRegistry", []string{"upstream", "delete", "up-1", "--yes"}, &v1.DeleteUpstreamRegistryRequest{UpstreamRegistryId: "up-1"}, &v1.DeleteUpstreamRegistryResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := endpoint(t, tc.method, tc.input, tc.response, 200, "")
			out, err := execute(tc.args, "stdin-secret\r\n")
			if err != nil {
				t.Fatal(err)
			}
			got := tc.response.ProtoReflect().New().Interface()
			if err := protojson.Unmarshal([]byte(out), got); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, tc.response) || calls.Load() != 1 {
				t.Fatalf("unexpected response %q or call count %d", out, calls.Load())
			}
			if strings.Contains(out, "stdin-secret") || strings.Contains(out, "org-test") {
				t.Fatal("credential leaked in output")
			}
		})
	}
}

func TestSharedUpstreamPasswordClearIsExplicit(t *testing.T) {
	endpoint(t, "UpdateUpstreamRegistry", &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: "up-1", Password: proto.String("")}, &v1.UpdateUpstreamRegistryResponse{}, 200, "")
	if _, err := execute([]string{"upstream", "update", "up-1", "--password-stdin"}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSharedUpstreamCanBeReusedByRepositories(t *testing.T) {
	createCalls := endpoint(t, "CreateUpstreamRegistry", &v1.CreateUpstreamRegistryRequest{Name: "dockerhub", UpstreamUrl: "https://registry-1.docker.io", Username: "robot", Password: "stdin-secret", AuthType: v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC}, &v1.CreateUpstreamRegistryResponse{UpstreamRegistry: &v1.UpstreamRegistry{Id: "shared-hub", Name: "dockerhub", HasPassword: true}}, 200, "")
	out, err := execute([]string{"upstream", "create", "dockerhub", "--url", "https://registry-1.docker.io", "--username", "robot", "--password-stdin"}, "stdin-secret")
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		UpstreamRegistry struct {
			ID string `json:"id"`
		} `json:"upstreamRegistry"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatal(err)
	}
	id := created.UpstreamRegistry.ID
	if id == "" {
		t.Fatal("missing ID for repository creation")
	}
	for _, local := range []string{"team/alpine", "team/alpine-mirror"} {
		calls := endpoint(t, "CreateRepository", &v1.CreateRepositoryRequest{Repository: local, Upstream: &v1.RepositoryUpstream{UpstreamRegistryId: id, UpstreamRepository: "library/alpine"}}, &v1.CreateRepositoryResponse{UpstreamRepository: &v1.UpstreamRepository{Repository: local, UpstreamRegistryId: id, UpstreamRepository: "library/alpine"}}, 200, "")
		if _, err := execute([]string{"repository", "create", local, "--upstream-id", id, "--upstream-repository", "library/alpine"}, ""); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("repository calls = %d", calls.Load())
		}
	}
	if createCalls.Load() != 1 {
		t.Fatalf("shared registry recreated: %d calls", createCalls.Load())
	}
}

func TestSharedUpstreamCredentialFailuresAreSafe(t *testing.T) {
	for _, op := range []string{"create", "update"} {
		for _, status := range []int{403, 501} {
			t.Run(fmt.Sprintf("%s/%d", op, status), func(t *testing.T) {
				code := "permission_denied"
				if status == 501 {
					code = "unimplemented"
				}
				var request proto.Message
				var args []string
				method := "UpdateUpstreamRegistry"
				if op == "create" {
					method = "CreateUpstreamRegistry"
					request = &v1.CreateUpstreamRegistryRequest{Name: "hub", UpstreamUrl: "https://registry.example", Password: "stdin-secret", AuthType: v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC}
					args = []string{"upstream", "create", "hub", "--url", "https://registry.example", "--password-stdin"}
				} else {
					request = &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: "up-1", Password: proto.String("stdin-secret")}
					args = []string{"upstream", "update", "up-1", "--password-stdin"}
				}
				calls := endpoint(t, method, request, nil, status, `{"code":"`+code+`","message":"stdin-secret org-test private details"}`)
				out, err := execute(args, "stdin-secret")
				if err == nil || err.Error() != "registry operation failed ("+code+")" || out != "" || calls.Load() != 1 {
					t.Fatalf("out=%q err=%v calls=%d", out, err, calls.Load())
				}
			})
		}
	}
}

func TestSharedUpstreamPasswordLimit(t *testing.T) {
	t.Setenv("DEPOT_API_URL", "http://127.0.0.1:1")
	t.Setenv("DEPOT_TOKEN", "org-test")
	for _, args := range [][]string{
		{"upstream", "create", "hub", "--url", "registry.example", "--password-stdin"},
		{"upstream", "update", "up-1", "--password-stdin"},
	} {
		out, err := execute(args, strings.Repeat("x", 65537))
		if err == nil || err.Error() != "password exceeds 64 KiB" || out != "" {
			t.Fatalf("out=%q err=%v", out, err)
		}
	}
}
