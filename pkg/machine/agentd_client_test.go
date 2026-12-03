package machine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func allowServer(t *testing.T, requests *[]AllowIPRequest, response map[string]any) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req AllowIPRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		*requests = append(*requests, req)
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func refusedServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return "http://" + address + "/"
}

func TestAllowBuilderIPSendsBuilderIP(t *testing.T) {
	var requests []AllowIPRequest
	server := allowServer(t, &requests, map[string]any{"success": true})

	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{server}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || len(requests[0].AllowIPs) != 1 || requests[0].AllowIPs[0] != "203.0.113.7" {
		t.Fatalf("unexpected requests: %+v", requests)
	}
}

func TestAllowBuilderIPUsesNextServerWhenConnectionFails(t *testing.T) {
	var requests []AllowIPRequest
	server := allowServer(t, &requests, map[string]any{"success": true})

	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{refusedServer(t), server}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("expected one request to the second server, got %d", len(requests))
	}
}

func TestAllowBuilderIPStopsAtFirstServerThatResponds(t *testing.T) {
	var first, second []AllowIPRequest
	firstServer := allowServer(t, &first, map[string]any{"error": "failed to add IPs"})
	secondServer := allowServer(t, &second, map[string]any{"success": true})

	err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{firstServer, secondServer})
	if err == nil || err.Error() != "HTTP request failed: failed to add IPs" {
		t.Fatalf("expected the error of the first server, got %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no request to the second server, got %d", len(second))
	}
}

func TestAllowBuilderIPIgnoresMissingServers(t *testing.T) {
	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{refusedServer(t), refusedServer(t)}); err != nil {
		t.Fatalf("expected no error without an allow server, got %v", err)
	}
}

func TestAllowBuilderIPRejectsHostname(t *testing.T) {
	if err := allowBuilderIP(context.Background(), "tcp://builder.example.com:443", nil); err == nil {
		t.Fatal("expected an error for an endpoint without an IP address")
	}
}
