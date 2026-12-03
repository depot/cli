package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	agentdAllowServer = "http://127.0.0.1:912/"
	// Depot CI also serves allow requests on the metadata address, which a job container
	// with its own network namespace can reach when the loopback address is not shared.
	depotCIMetadataAllowServer = "http://169.254.169.253:912/"
)

type AllowIPRequest struct {
	AllowIPs []string `json:"allowIPs"`
}

func AllowBuilderIPViaHTTP(ctx context.Context, endpoint string, depotCI bool) error {
	servers := []string{agentdAllowServer}
	if depotCI {
		servers = append(servers, depotCIMetadataAllowServer)
	}
	return allowBuilderIP(ctx, endpoint, servers)
}

// allowBuilderIP sends the builder IP to the first server that accepts a connection.
// When no server accepts a connection, the host has no egress filter, so it returns nil.
func allowBuilderIP(ctx context.Context, endpoint string, servers []string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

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
		DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		DisableKeepAlives: true,
	}}
	for _, server := range servers {
		resp, err := postAllowRequest(ctx, client, server, reqJSON)
		if err != nil {
			continue
		}
		return readAllowResponse(resp)
	}
	return nil
}

func postAllowRequest(ctx context.Context, client *http.Client, server string, body []byte) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, server, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	return client.Do(httpReq)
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
