package helpers

import "testing"

func TestIsRunningInDepotCI(t *testing.T) {
	env := map[string]string{
		"GITHUB_ACTIONS": "true",
		"RUNNER_NAME":    DepotCIRunnerName,
		"DEPOT_ORG_ID":   "org-1",
	}
	getenv := func(key string) string { return env[key] }

	if !IsRunningInDepotCI(getenv) {
		t.Fatal("expected Depot CI environment")
	}
	env["DEPOT_ORG_ID"] = " "
	if IsRunningInDepotCI(getenv) {
		t.Fatal("expected missing org to disable Depot CI environment")
	}
	env["DEPOT_ORG_ID"] = "org-1"
	env["RUNNER_NAME"] = "GitHub Actions 2"
	if IsRunningInDepotCI(getenv) {
		t.Fatal("expected another runner name to disable Depot CI environment")
	}
}
