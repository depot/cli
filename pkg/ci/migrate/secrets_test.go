package migrate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectSecretsFromFileSimple(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "simple.yml", "token: ${{ secrets.NPM_TOKEN }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"NPM_TOKEN"})
}

func TestDetectSecretsFromFileWithDefaultExpression(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "default.yml", "token: ${{ secrets.X || 'default' }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"X"})
}

func TestDetectSecretsFromFileWithOperatorNoSpaces(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "operator.yml", "if: ${{ secrets.DEPLOY_KEY!='' }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"DEPLOY_KEY"})
}

func TestDetectSecretsFromFileNoFalsePositive(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "env.yml", "value: ${{ env.SOME_VAR }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	if len(secrets) != 0 {
		t.Fatalf("expected no secrets, got %v", secrets)
	}
}

func TestDetectVariablesFromFile(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "vars.yml", "value: ${{ vars.MY_VAR }}\n")

	variables, err := DetectVariablesFromFile(path)
	if err != nil {
		t.Fatalf("DetectVariablesFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, variables, []string{"MY_VAR"})
}

func TestDetectVariablesFromFileWithOperatorNoSpaces(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "vars-operator.yml", "if: ${{ vars.ENV&&true }}\n")

	variables, err := DetectVariablesFromFile(path)
	if err != nil {
		t.Fatalf("DetectVariablesFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, variables, []string{"ENV"})
}

func TestDetectSecretsFromFileMultipleDeduplicated(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "multi.yml", "a: ${{ secrets.A }}\nb: ${{ secrets.B }}\nc: ${{ secrets.A }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"A", "B"})
}

func TestDetectSecretsFromDirDeduplicatesAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	writeTempTextFile(t, dir, "one.yml", "a: ${{ secrets.SHARED }}\n")
	writeTempTextFile(t, dir, "two.yaml", "b: ${{ secrets.SHARED }}\nc: ${{ secrets.OTHER }}\n")

	secrets, err := DetectSecretsFromDir(dir)
	if err != nil {
		t.Fatalf("DetectSecretsFromDir failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"OTHER", "SHARED"})
}

func TestDetectSecretsFromFileGitHubToken(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "github-token.yml", "token: ${{ secrets.GITHUB_TOKEN }}\n")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{"GITHUB_TOKEN"})
}

func TestDetectSecretsFromFileCompoundExpressions(t *testing.T) {
	content := `
fallback: ${{ secrets.PRIMARY || secrets.FALLBACK }}
negated: ${{ !secrets.OPT_OUT }}
condition: ${{ github.event_name == 'push' && secrets.DEPLOY_KEY != '' }}
formatted: ${{ format('Bearer {0}', secrets.API_TOKEN) }}
multiline: ${{
  github.ref == 'refs/heads/main' &&
  secrets.MULTILINE_SECRET != ''
}}
ignored_literal: ${{ 'secrets.IN_STRING' }}
ignored_prefixed: ${{ my_secrets.PREFIXED }}
ignored_nested: ${{ foo.secrets.NESTED }}
ignored_chained: ${{ secrets.CHAINED.sub }}
ignored_outside: secrets.OUTSIDE_EXPR
`
	path := writeTempTextFile(t, t.TempDir(), "compound-secrets.yml", content)

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, secrets, []string{
		"API_TOKEN",
		"DEPLOY_KEY",
		"FALLBACK",
		"MULTILINE_SECRET",
		"OPT_OUT",
		"PRIMARY",
	})
}

func TestDetectVariablesFromFileCompoundExpressions(t *testing.T) {
	content := `
fallback: ${{ vars.REGION || vars.DEFAULT_REGION }}
negated: ${{ !vars.SKIP_DEPLOY && vars.ENV == 'prod' }}
formatted: ${{ format('{0}-{1}', vars.PREFIX, vars.SUFFIX) }}
ignored_literal: ${{ 'vars.IN_STRING' }}
ignored_prefixed: ${{ my_vars.PREFIXED }}
ignored_nested: ${{ foo.vars.NESTED }}
ignored_chained: ${{ vars.CHAINED.sub }}
ignored_outside: vars.OUTSIDE_EXPR
`
	path := writeTempTextFile(t, t.TempDir(), "compound-vars.yml", content)

	variables, err := DetectVariablesFromFile(path)
	if err != nil {
		t.Fatalf("DetectVariablesFromFile failed: %v", err)
	}

	assertStringSliceEqual(t, variables, []string{
		"DEFAULT_REGION",
		"ENV",
		"PREFIX",
		"REGION",
		"SKIP_DEPLOY",
		"SUFFIX",
	})
}

func TestDetectSecretsAndVariablesFromFileEmpty(t *testing.T) {
	path := writeTempTextFile(t, t.TempDir(), "empty.yml", "")

	secrets, err := DetectSecretsFromFile(path)
	if err != nil {
		t.Fatalf("DetectSecretsFromFile failed: %v", err)
	}
	if len(secrets) != 0 {
		t.Fatalf("expected no secrets, got %v", secrets)
	}

	variables, err := DetectVariablesFromFile(path)
	if err != nil {
		t.Fatalf("DetectVariablesFromFile failed: %v", err)
	}
	if len(variables) != 0 {
		t.Fatalf("expected no variables, got %v", variables)
	}
}

func writeTempTextFile(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write file %s: %v", path, err)
	}

	return path
}
