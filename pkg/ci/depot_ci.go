package ci

import "strings"

const DepotCIRunnerName = "Depot CI"

func IsRunningInDepotCI(getenv func(string) string) bool {
	return getenv("GITHUB_ACTIONS") == "true" &&
		getenv("RUNNER_NAME") == DepotCIRunnerName &&
		strings.TrimSpace(getenv("DEPOT_ORG_ID")) != ""
}
