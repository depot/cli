package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

const (
	hostAllowServer = "http://127.0.0.1:912/"
	// Depot CI and Depot GitHub Actions runners also serve allow requests on this address.
	// A container with its own network namespace, such as a devcontainer, cannot reach the loopback
	// address of the host, but it can reach this one.
	containerAllowServer = "http://169.254.169.253:912/"
)

// allowLimits bound one request to one allow server.
type allowLimits struct {
	dial    time.Duration
	attempt time.Duration
}

var defaultAllowLimits = allowLimits{dial: 2 * time.Second, attempt: 10 * time.Second}

type AllowIPRequest struct {
	AllowIPs []string `json:"allowIPs"`
}

func AllowBuilderIPViaHTTP(ctx context.Context, endpoint string, depotCI bool) error {
	servers := []string{hostAllowServer}
	if depotCI {
		servers = append(servers, containerAllowServer)
	}
	return allowBuilderIP(ctx, endpoint, servers, defaultAllowLimits)
}

// allowRejectedBuilderIP asks the egress filter that rejected a connection to the builder to allow it.
// The CLI cannot tell whether the filter runs on this host or outside its container, so it tries both servers.
func allowRejectedBuilderIP(ctx context.Context, endpoint string) error {
	return allowBuilderIP(ctx, endpoint, []string{hostAllowServer, containerAllowServer}, defaultAllowLimits)
}

// rejectedByEgressFilter reports whether an egress filter on the host rejected a connection.
// The network policy of a Depot runner rejects a connection to an address that it does not allow
// with an ICMP error, which the dialer reports as "no route to host".
func rejectedByEgressFilter(err error) bool {
	return errors.Is(err, syscall.EHOSTUNREACH)
}

// allowBuilderIP sends the builder IP to the first server that answers within limits.
// When no server answers, the host has no egress filter, so it returns nil.
func allowBuilderIP(ctx context.Context, endpoint string, servers []string, limits allowLimits) error {
	ip, err := extractIPFromEndpoint(endpoint)
	if err != nil {
		return fmt.Errorf("failed to extract IP from endpoint: %w", err)
	}

	reqJSON, err := json.Marshal(AllowIPRequest{AllowIPs: []string{ip}})
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	client := &http.Client{Transport: &http.Transport{
		Proxy:             nil,
		DialContext:       (&net.Dialer{Timeout: limits.dial}).DialContext,
		DisableKeepAlives: true,
	}}
	for _, server := range servers {
		answered, err := postAllowRequest(ctx, client, server, reqJSON, limits.attempt)
		if answered {
			return err
		}
	}
	return nil
}

// postAllowRequest reports whether server answered, and the error of its answer.
func postAllowRequest(ctx context.Context, client *http.Client, server string, body []byte, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, server, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return false, err
	}
	return true, readAllowResponse(resp)
}

func readAllowResponse(resp *http.Response) error {
	defer resp.Body.Close()

	var response map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		return fmt.Errorf("failed to decode HTTP response: %w", err)
	}

	if success, ok := response["success"].(bool); ok && success {
		return nil
	}

	if errMsg, ok := response["error"].(string); ok {
		return fmt.Errorf("HTTP request failed: %s", errMsg)
	}

	return fmt.Errorf("unexpected HTTP response: %v", response)
}

func extractIPFromEndpoint(endpoint string) (string, error) {
	endpoint = strings.TrimPrefix(endpoint, "tcp://")

	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", fmt.Errorf("failed to split host and port: %w", err)
	}

	if net.ParseIP(host) == nil {
		return "", fmt.Errorf("not a valid IP address: %s", host)
	}

	return host, nil
}
