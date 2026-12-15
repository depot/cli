package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	civ1 "github.com/depot/cli/pkg/proto/depot/ci/v1"
	"github.com/depot/cli/pkg/proto/depot/ci/v1/civ1connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

type jobHandler struct {
	civ1connect.UnimplementedCIServiceHandler
	call func(*connect.Request[civ1.GetJobRequest]) (*civ1.GetJobResponse, error)
}

func (h jobHandler) GetJob(_ context.Context, req *connect.Request[civ1.GetJobRequest]) (*connect.Response[civ1.GetJobResponse], error) {
	response, err := h.call(req)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(response), nil
}

func runJob(t *testing.T, response *civ1.GetJobResponse, args ...string) (string, error) {
	t.Helper()
	_, handler := civ1connect.NewCIServiceHandler(jobHandler{call: func(req *connect.Request[civ1.GetJobRequest]) (*civ1.GetJobResponse, error) {
		if req.Msg.JobId != "job-a" || req.Header().Get("Authorization") != "Bearer test-token" || req.Header().Get("X-Depot-Org") != "org-a" {
			t.Fatalf("incorrect request: %v, headers: %v", req.Msg, req.Header())
		}
		return response, nil
	}})
	server := httptest.NewServer(h2c.NewHandler(handler, &http2.Server{}))
	t.Cleanup(server.Close)
	t.Setenv("DEPOT_API_URL", server.URL)
	cmd := NewCmdJob()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(append(args, "--token", "test-token", "--org", "org-a"))
	err := cmd.Execute()
	return out.String(), err
}

func jobFixture() *civ1.GetJobResponse {
	return &civ1.GetJobResponse{
		JobId: "job-a", JobDisplayName: "Test", WorkflowPath: ".depot/workflows/ci.yml", JobStatus: "failed", JobConclusion: "timed_out",
		RunsOn: &civ1.JobDetailRunsOn{Labels: []string{"depot-ubuntu-24.04-4"}},
		Attempts: []*civ1.JobDetailAttempt{
			{AttemptId: "attempt-1", Attempt: 1, Status: "failed", Conclusion: "failure", ErrorMessage: "Step 3 (Test): script exited with code 137"},
			{AttemptId: "attempt-2", Attempt: 2, Status: "failed", Conclusion: "timed_out", EndReason: "timed_out", IsCurrent: true,
				Runner: &civ1.JobDetailAttemptRunner{Cpus: 4, MemoryMb: 16384, DiskGb: 150, Architecture: "amd64"}},
		},
	}
}

func TestJobJSONKeepsAnUnreportedRunnerAbsent(t *testing.T) {
	out, err := runJob(t, jobFixture(), "job-a", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		RunsOn   struct{ Labels []string } `json:"runs_on"`
		Attempts []struct {
			EndReason string                 `json:"end_reason"`
			Runner    map[string]interface{} `json:"runner"`
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.RunsOn.Labels[0] != "depot-ubuntu-24.04-4" || len(got.Attempts) != 2 {
		t.Fatalf("unexpected answer: %s", out)
	}
	if got.Attempts[0].Runner != nil || got.Attempts[0].EndReason != "" {
		t.Fatalf("an attempt with no reported runner must not show one: %s", out)
	}
	if got.Attempts[1].Runner["memory_mb"] != float64(16384) || got.Attempts[1].Runner["cpus"] != float64(4) || got.Attempts[1].EndReason != "timed_out" {
		t.Fatalf("runner or end reason missing: %s", out)
	}
}

func TestJobTextShowsEachAttemptsRunnerAndDashesForUnknown(t *testing.T) {
	out, err := runJob(t, jobFixture(), "--job", "job-a")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.Contains(out, "Runs on:  depot-ubuntu-24.04-4") || len(lines) != 8 {
		t.Fatalf("unexpected text:\n%s", out)
	}
	first, second := strings.Fields(lines[6]), strings.Fields(lines[7])
	if strings.Join(first[:9], " ") != "1 attempt-1 failed failure - - - - -" {
		t.Fatalf("unknown values must be dashes: %q", lines[6])
	}
	if strings.Join(second, " ") != "2 attempt-2 failed timed_out timed_out 4 16384 MiB 150 GiB amd64 -" {
		t.Fatalf("unexpected row: %q", lines[7])
	}
}

func TestJobTextShowsARequestedSizeAndAJobErrorWithNoAttempts(t *testing.T) {
	out, err := runJob(t, &civ1.GetJobResponse{
		JobId: "job-a", JobStatus: "failed", JobErrorMessage: "base image was not found",
		RunsOn: &civ1.JobDetailRunsOn{Image: "registry.example/app:1", Cpus: 8, MemoryGb: 32},
	}, "job-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Runs on:  image registry.example/app:1, 8 CPUs, 32 GB", "Error:    base image was not found", "No attempts yet."} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestJobRequiresOneJobID(t *testing.T) {
	if _, err := runJob(t, jobFixture()); err == nil || !strings.Contains(err.Error(), "job ID is required") {
		t.Fatalf("expected a missing job ID error, got %v", err)
	}
	if _, err := runJob(t, jobFixture(), "job-a", "--job", "job-a"); err == nil {
		t.Fatal("expected a positional ID and --job together to be refused")
	}
}
