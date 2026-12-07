package machine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/errors"
)

var testLimits = allowLimits{dial: time.Second, attempt: 5 * time.Second}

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

	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{server}, testLimits); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || len(requests[0].AllowIPs) != 1 || requests[0].AllowIPs[0] != "203.0.113.7" {
		t.Fatalf("unexpected requests: %+v", requests)
	}
}

func TestAllowBuilderIPUsesNextServerWhenConnectionFails(t *testing.T) {
	var requests []AllowIPRequest
	server := allowServer(t, &requests, map[string]any{"success": true})

	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{refusedServer(t), server}, testLimits); err != nil {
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

	err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{firstServer, secondServer}, testLimits)
	if err == nil || err.Error() != "HTTP request failed: failed to add IPs" {
		t.Fatalf("expected the error of the first server, got %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no request to the second server, got %d", len(second))
	}
}

func TestAllowBuilderIPIgnoresMissingServers(t *testing.T) {
	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{refusedServer(t), refusedServer(t)}, testLimits); err != nil {
		t.Fatalf("expected no error without an allow server, got %v", err)
	}
}

// silentServer accepts connections and never answers.
func silentServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return "http://" + listener.Addr().String() + "/"
}

func TestAllowBuilderIPUsesNextServerWhenAServerDoesNotAnswer(t *testing.T) {
	var requests []AllowIPRequest
	server := allowServer(t, &requests, map[string]any{"success": true})
	limits := allowLimits{dial: time.Second, attempt: 100 * time.Millisecond}

	start := time.Now()
	if err := allowBuilderIP(context.Background(), "tcp://203.0.113.7:443", []string{silentServer(t), server}, limits); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("expected one request to the second server, got %d", len(requests))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected the silent server to cost at most the attempt limit, took %s", elapsed)
	}
}

func rejectedDialError() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}
}

func TestDialBuilderAllowsTheBuilderAfterARejection(t *testing.T) {
	var allowed []string
	m := &Machine{Addr: "tcp://203.0.113.7:443", allowBuilder: func(_ context.Context, endpoint string) error {
		allowed = append(allowed, endpoint)
		return nil
	}}
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	dials := 0
	dial := func(context.Context) (net.Conn, error) {
		dials++
		if dials == 1 {
			return nil, rejectedDialError()
		}
		return client, nil
	}

	conn, err := m.DialBuilder(context.Background(), dial)
	if err != nil || conn != client {
		t.Fatalf("expected the second dial to connect, got %v, %v", conn, err)
	}
	if len(allowed) != 1 || allowed[0] != m.Addr {
		t.Fatalf("expected one allow request for the builder, got %v", allowed)
	}
}

func TestDialBuilderAsksOnlyOnceForEachMachine(t *testing.T) {
	requests := 0
	m := &Machine{Addr: "tcp://203.0.113.7:443", allowBuilder: func(context.Context, string) error {
		requests++
		return nil
	}}
	dials := 0
	dial := func(context.Context) (net.Conn, error) {
		dials++
		return nil, rejectedDialError()
	}

	for range 3 {
		if _, err := m.DialBuilder(context.Background(), dial); !errors.Is(err, syscall.EHOSTUNREACH) {
			t.Fatalf("expected the rejection, got %v", err)
		}
	}
	if requests != 1 || dials != 4 {
		t.Fatalf("expected 1 allow request and 4 dials, got %d and %d", requests, dials)
	}
}

func TestDialBuilderDoesNotAskAfterOtherErrors(t *testing.T) {
	requests := 0
	m := &Machine{Addr: "tcp://203.0.113.7:443", allowBuilder: func(context.Context, string) error {
		requests++
		return nil
	}}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}

	if _, err := m.DialBuilder(context.Background(), func(context.Context) (net.Conn, error) { return nil, refused }); err != refused {
		t.Fatalf("expected the dial error, got %v", err)
	}
	if requests != 0 {
		t.Fatalf("expected no allow request, got %d", requests)
	}
}
