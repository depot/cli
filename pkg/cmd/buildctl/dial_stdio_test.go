package buildctl

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"connectrpc.com/connect"
	cliv1 "github.com/depot/cli/pkg/proto/depot/cli/v1"
	"github.com/depot/cli/pkg/proto/depot/cli/v1/cliv1connect"
	control "github.com/moby/buildkit/api/services/control"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const dialStdioEnv = "DEPOT_TEST_DIAL_STDIO"

// TestMain runs dial-stdio instead of the tests in the child process of startDialStdio.
func TestMain(m *testing.M) {
	if os.Getenv(dialStdioEnv) == "" {
		os.Exit(m.Run())
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// The Ref of a solve request selects how the fake builder answers it.
const (
	solveSucceeds = "succeeds"
	solveFails    = "fails"
	solveHangs    = "hangs"
)

func TestDialStdioReportsBuildResult(t *testing.T) {
	tests := []struct {
		name   string
		solves []string
		want   string
	}{
		{name: "client disconnects after the solve succeeds", solves: []string{solveSucceeds}, want: "success"},
		{name: "client disconnects after the solve fails", solves: []string{solveFails}, want: "error"},
		{name: "client disconnects during the solve", solves: []string{solveHangs}, want: "canceled"},
		{name: "client disconnects after one of two solves", solves: []string{solveSucceeds, solveHangs}, want: "canceled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := startFakeBuilder(t)
			finished := startFakeAPI(t, builder)
			conn, disconnect, done := startDialStdio(t)

			client := control.NewControlClient(conn)
			// buildx lists the workers before it starts a build.
			if _, err := client.ListWorkers(t.Context(), &control.ListWorkersRequest{}); err != nil {
				t.Fatal(err)
			}
			for _, ref := range tt.solves {
				if ref == solveHangs {
					go func() { _, _ = client.Solve(context.Background(), &control.SolveRequest{Ref: ref}) }()
					receive(t, builder.hanging, "the builder did not receive the solve")
					continue
				}
				_, err := client.Solve(t.Context(), &control.SolveRequest{Ref: ref})
				if (err != nil) != (ref == solveFails) {
					t.Fatalf("solve %q returned error %v", ref, err)
				}
			}

			go disconnect()

			if err := receive(t, done, "dial-stdio did not exit after the client disconnected"); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, finished, "the build was not finished"); got != tt.want {
				t.Errorf("build reported as %q, want %q", got, tt.want)
			}
		})
	}
}

func receive[T any](t *testing.T, ch <-chan T, message string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatal(message)
		panic("unreachable")
	}
}

// startDialStdio runs dial-stdio in a child process, as docker buildx does. It
// returns a connection to it, a function that disconnects as a killed client
// does, without canceling calls first, and a channel that receives the exit error.
func startDialStdio(t *testing.T) (*grpc.ClientConn, func(), <-chan error) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), dialStdioEnv+"=1")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	conn := &pipeConn{stdout: stdout, stdin: stdin}
	disconnect := func() {
		_ = conn.Close()
		done <- cmd.Wait()
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	client, err := grpc.NewClient("passthrough:///dial-stdio",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return conn, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, disconnect, done
}

// pipeConn is a net.Conn over the standard input and output of dial-stdio.
// Close leaves stdout open, as docker exec does when its client exits.
type pipeConn struct {
	StdioConn
	stdout io.Reader
	stdin  io.WriteCloser
}

func (c *pipeConn) Read(b []byte) (int, error)  { return c.stdout.Read(b) }
func (c *pipeConn) Write(b []byte) (int, error) { return c.stdin.Write(b) }
func (c *pipeConn) Close() error                { return c.stdin.Close() }

type fakeBuilder struct {
	control.UnimplementedControlServer
	hanging chan struct{}
	addr    string
	caCert  string
}

func startFakeBuilder(t *testing.T) *fakeBuilder {
	t.Helper()
	// Use the certificate that httptest includes for example.com.
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	defer certs.Close()

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs.TLS.Certificates})
	if err != nil {
		t.Fatal(err)
	}
	builder := &fakeBuilder{
		hanging: make(chan struct{}, 1),
		addr:    "tcp://" + listener.Addr().String(),
		caCert:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate().Raw})),
	}
	server := grpc.NewServer()
	control.RegisterControlServer(server, builder)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return builder
}

func (b *fakeBuilder) Solve(ctx context.Context, req *control.SolveRequest) (*control.SolveResponse, error) {
	switch req.Ref {
	case solveFails:
		return nil, status.Error(codes.Unknown, "process did not complete successfully")
	case solveHangs:
		b.hanging <- struct{}{}
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return &control.SolveResponse{}, nil
}

type fakeAPI struct {
	cliv1connect.UnimplementedBuildServiceHandler
	builder  *fakeBuilder
	finished chan string
}

// startFakeAPI returns a channel that receives the result of each FinishBuild call.
func startFakeAPI(t *testing.T, builder *fakeBuilder) <-chan string {
	t.Helper()
	api := &fakeAPI{builder: builder, finished: make(chan string, 1)}
	mux := http.NewServeMux()
	mux.Handle(cliv1connect.NewBuildServiceHandler(api))
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	t.Cleanup(server.Close)

	t.Setenv("DEPOT_API_URL", server.URL)
	t.Setenv("DEPOT_PROJECT_ID", "project")
	t.Setenv("DEPOT_TOKEN", "token")
	t.Setenv("DEPOT_PLATFORM", "amd64")
	t.Setenv("DEPOT_BUILD_ID", "")
	return api.finished
}

func (a *fakeAPI) CreateBuild(context.Context, *connect.Request[cliv1.CreateBuildRequest]) (*connect.Response[cliv1.CreateBuildResponse], error) {
	return connect.NewResponse(&cliv1.CreateBuildResponse{BuildId: "build", BuildToken: "build-token"}), nil
}

func (a *fakeAPI) GetBuildKitConnection(context.Context, *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
	return connect.NewResponse(&cliv1.GetBuildKitConnectionResponse{
		Connection: &cliv1.GetBuildKitConnectionResponse_Active{
			Active: &cliv1.GetBuildKitConnectionResponse_ActiveConnection{
				Endpoint:   a.builder.addr,
				ServerName: "example.com",
				CaCert:     &cliv1.Cert{Cert: a.builder.caCert},
				Cert:       &cliv1.Cert{},
			},
		},
	}), nil
}

func (a *fakeAPI) ReportBuildHealth(context.Context, *connect.Request[cliv1.ReportBuildHealthRequest]) (*connect.Response[cliv1.ReportBuildHealthResponse], error) {
	return connect.NewResponse(&cliv1.ReportBuildHealthResponse{}), nil
}

func (a *fakeAPI) FinishBuild(_ context.Context, req *connect.Request[cliv1.FinishBuildRequest]) (*connect.Response[cliv1.FinishBuildResponse], error) {
	switch req.Msg.Result.(type) {
	case *cliv1.FinishBuildRequest_Success:
		a.finished <- "success"
	case *cliv1.FinishBuildRequest_Canceled:
		a.finished <- "canceled"
	case *cliv1.FinishBuildRequest_Error:
		a.finished <- "error"
	default:
		a.finished <- "no result"
	}
	return connect.NewResponse(&cliv1.FinishBuildResponse{}), nil
}
