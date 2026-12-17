package api

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"buf.build/gen/go/depot/api/connectrpc/go/depot/core/v1/corev1connect"
	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/proto/depot/agent/v1/agentv1connect"
	"github.com/depot/cli/pkg/proto/depot/build/v1/buildv1connect"
	"github.com/depot/cli/pkg/proto/depot/checks/v1/checksv1connect"
	"github.com/depot/cli/pkg/proto/depot/ci/v1/civ1connect"
	"github.com/depot/cli/pkg/proto/depot/cli/v1/cliv1connect"
	"github.com/depot/cli/pkg/proto/depot/cli/v1beta1/cliv1beta1connect"
	"github.com/depot/cli/pkg/proto/depot/code/apps/v1beta1/appsv1beta1connect"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	"github.com/depot/cli/pkg/proto/depot/git/v1/gitv1connect"
	"github.com/depot/cli/pkg/proto/depot/registry/v1beta1/registryv1beta1connect"
	"github.com/depot/cli/pkg/runtoken"
	"golang.org/x/net/http2"
)

func NewBuildClient() cliv1connect.BuildServiceClient {
	return cliv1connect.NewBuildServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewCoreBuildClient() corev1connect.BuildServiceClient {
	return corev1connect.NewBuildServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewLoginClient() cliv1beta1connect.LoginServiceClient {
	return cliv1beta1connect.NewLoginServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewProjectsClient() cliv1beta1connect.ProjectsServiceClient {
	return cliv1beta1connect.NewProjectsServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewOrganizationsClient() corev1connect.OrganizationServiceClient {
	return corev1connect.NewOrganizationServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewCreditClient() corev1connect.CreditServiceClient {
	return corev1connect.NewCreditServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewBillingClient() corev1connect.BillingServiceClient {
	return corev1connect.NewBillingServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewSDKProjectsClient() corev1connect.ProjectServiceClient {
	return corev1connect.NewProjectServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewPushClient() cliv1connect.PushServiceClient {
	return cliv1connect.NewPushServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewClaudeClient() agentv1connect.ClaudeServiceClient {
	return agentv1connect.NewClaudeServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewSessionClient() agentv1connect.SessionServiceClient {
	return agentv1connect.NewSessionServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewSandboxClient() agentv1connect.SandboxServiceClient {
	return agentv1connect.NewSandboxServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

// NewSDKRegistryClient addresses the public organization Registry API.
func NewSDKRegistryClient() registryv1beta1connect.RegistryServiceClient {
	return registryv1beta1connect.NewRegistryServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewRegistryClient() buildv1connect.RegistryServiceClient {
	return buildv1connect.NewRegistryServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewSecretServiceClient() civ1connect.SecretServiceClient {
	return civ1connect.NewSecretServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewVariableServiceClient() civ1connect.VariableServiceClient {
	return civ1connect.NewVariableServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewComputeClient() civ1connect.DepotComputeServiceClient {
	baseURL := getExecBaseURL()
	return civ1connect.NewDepotComputeServiceClient(getHTTPClient(baseURL), baseURL, WithUserAgent(), connect.WithGRPC())
}

func NewMigrationClient() civ1connect.MigrationServiceClient {
	return civ1connect.NewMigrationServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewCheckClient() checksv1connect.CheckServiceClient {
	return checksv1connect.NewCheckServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewReviewAgentClient() checksv1connect.ReviewAgentServiceClient {
	return checksv1connect.NewReviewAgentServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewGitRepositoryClient() gitv1connect.RepositoryServiceClient {
	return gitv1connect.NewRepositoryServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewMergeRequestClient() codev1beta2connect.MergeRequestServiceClient {
	return codev1beta2connect.NewMergeRequestServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewMergeRequestReviewClient() codev1beta2connect.MergeRequestReviewServiceClient {
	return codev1beta2connect.NewMergeRequestReviewServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewRulesetClient() codev1beta2connect.RulesetServiceClient {
	return codev1beta2connect.NewRulesetServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewWebhookClient() codev1beta2connect.WebhookServiceClient {
	return codev1beta2connect.NewWebhookServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewMergeQueueClient() codev1beta2connect.MergeQueueServiceClient {
	return codev1beta2connect.NewMergeQueueServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

// Unserved reports whether the API does not serve the method called: the organization does not have the feature, or
// the API predates the service. An API that predates a whole service answers 404 "Route ... not found", which
// arrives as an unknown error.
func Unserved(err error) bool {
	var failure *connect.Error
	if !errors.As(err, &failure) {
		return false
	}
	message := failure.Message()
	missingRoute := failure.Code() == connect.CodeUnknown && strings.HasPrefix(message, "Route ") && strings.HasSuffix(message, " not found")
	return failure.Code() == connect.CodeUnimplemented || missingRoute
}

func WithAuthentication[T any](req *connect.Request[T], token string) *connect.Request[T] {
	req.Header().Add("Authorization", "Bearer "+token)
	return req
}

func WithAuthenticationAndOrg[T any](req *connect.Request[T], token, orgID string) *connect.Request[T] {
	req.Header().Add("Authorization", "Bearer "+token)
	if orgID != "" {
		req.Header().Add("x-depot-org", orgID)
	}
	return req
}

// getHTTPClient returns an HTTP client configured for the given base URL.
// If the URL uses HTTP (not HTTPS), it configures h2c support for HTTP/2 over cleartext.
func getHTTPClient(baseURL string) *http.Client {
	if strings.HasPrefix(baseURL, "http://") {
		// Configure h2c (HTTP/2 over cleartext) for non-TLS connections
		return runtoken.WrapClient(&http.Client{
			Transport: &http2.Transport{
				AllowHTTP: true,
				DialTLS: func(network, addr string, _ *tls.Config) (net.Conn, error) {
					return net.Dial(network, addr)
				},
			},
		})
	}

	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return runtoken.WrapClient(http.DefaultClient)
	}

	transport := t.Clone()
	transport.DialContext = RacingDialer(
		RetryDialUntilSuccess(500*time.Millisecond),
		DefaultHTTPDialer(),
	)

	racingClient := &http.Client{
		Transport: transport,
	}

	return runtoken.WrapClient(racingClient)
}

func getBaseURL() string {
	baseURL := os.Getenv("DEPOT_API_URL")
	if baseURL == "" {
		baseURL = "https://api.depot.dev"
	}
	return baseURL
}

func getExecBaseURL() string {
	baseURL := os.Getenv("DEPOT_EXEC_URL")
	if baseURL == "" {
		baseURL = "https://exec.depot.dev"
	}
	return baseURL
}

func NewDepotAgentLaunchClient() agentv1connect.DepotAgentLaunchServiceClient {
	return agentv1connect.NewDepotAgentLaunchServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewDepotAgentClient() agentv1connect.DepotAgentServiceClient {
	return agentv1connect.NewDepotAgentServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewAppRuntimeClient() appsv1beta1connect.AppRuntimeServiceClient {
	return appsv1beta1connect.NewAppRuntimeServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewCodeClient() codev1beta2connect.CodeServiceClient {
	return codev1beta2connect.NewCodeServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewReleaseMigrationClient() codev1beta2connect.ReleaseMigrationServiceClient {
	return codev1beta2connect.NewReleaseMigrationServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}

func NewReleaseClient() codev1beta2connect.ReleaseServiceClient {
	return codev1beta2connect.NewReleaseServiceClient(getHTTPClient(getBaseURL()), getBaseURL(), WithUserAgent())
}
