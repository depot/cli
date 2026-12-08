package coderepo

import "testing"

func TestMergeRequestWebURL(t *testing.T) {
	for _, tc := range []struct{ org, repo, mr, want string }{
		{"test-org", "repo1", "mr_1", "https://depot.dev/orgs/test-org/code/repositories/repo1/changes/mr_1"},
		// The shape real IDs have: a merge request's is "mr_" and lowercase letters and digits.
		{"a1b2c3d4e5f6", "r7s8t9u0v1", "mr_k8h2nq7t84", "https://depot.dev/orgs/a1b2c3d4e5f6/code/repositories/r7s8t9u0v1/changes/mr_k8h2nq7t84"},
		{"", "repo1", "mr1", ""},
		{"test-org", "", "mr1", ""},
		{"test-org", "repo1", "", ""},
		{"test-org", "repo1", "../mr1", ""},
		{"test-org", "repo/1", "mr1", ""},
		{"test_org", "repo_1", "mr_1", "https://depot.dev/orgs/test_org/code/repositories/repo_1/changes/mr_1"},
		{"test org", "repo1", "mr1?x=1", ""},
	} {
		if got := MergeRequestWebURL(tc.org, tc.repo, tc.mr); got != tc.want {
			t.Errorf("MergeRequestWebURL(%q, %q, %q) = %q, want %q", tc.org, tc.repo, tc.mr, got, tc.want)
		}
	}
}
