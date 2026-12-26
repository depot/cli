package migrate

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	expressionRegex   = regexp.MustCompile(`(?s)\$\{\{(.*?)\}\}`)
	singleQuotedRegex = regexp.MustCompile(`'(?:''|[^'])*'`)
	secretRegex       = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])secrets\.([A-Za-z_][A-Za-z0-9_]*)`)
	variableRegex     = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])vars\.([A-Za-z_][A-Za-z0-9_]*)`)
)

// DetectSecretsFromFile scans a file's raw content for ${{ secrets.X }} references.
func DetectSecretsFromFile(path string) ([]string, error) {
	return detectMatchesFromFile(path, secretRegex)
}

// DetectVariablesFromFile scans a file's raw content for ${{ vars.X }} references.
func DetectVariablesFromFile(path string) ([]string, error) {
	return detectMatchesFromFile(path, variableRegex)
}

// DetectSecretsFromDir scans all .yml/.yaml files in a directory for secrets.
func DetectSecretsFromDir(dir string) ([]string, error) {
	return detectMatchesFromDir(dir, secretRegex)
}

// DetectVariablesFromDir scans all .yml/.yaml files in a directory for variables.
func DetectVariablesFromDir(dir string) ([]string, error) {
	return detectMatchesFromDir(dir, variableRegex)
}

func detectMatchesFromFile(path string, re *regexp.Regexp) ([]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	expressions := expressionRegex.FindAllStringSubmatch(string(content), -1)
	values := make([]string, 0, len(expressions))
	for _, exprMatch := range expressions {
		if len(exprMatch) < 2 {
			continue
		}
		expr := singleQuotedRegex.ReplaceAllString(exprMatch[1], " ")
		for _, idx := range re.FindAllStringSubmatchIndex(expr, -1) {
			if len(idx) < 4 {
				continue
			}
			end := idx[3]
			if end < len(expr) && expr[end] == '.' {
				continue
			}
			values = append(values, expr[idx[2]:end])
		}
	}

	return dedupeSorted(values), nil
}

func detectMatchesFromDir(dir string, re *regexp.Regexp) ([]string, error) {
	all := make([]string, 0)
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".yml" && ext != ".yaml" {
			return nil
		}

		matches, err := detectMatchesFromFile(path, re)
		if err != nil {
			return err
		}
		all = append(all, matches...)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return dedupeSorted(all), nil
}

func dedupeSorted(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if v != "" {
			seen[v] = struct{}{}
		}
	}

	result := make([]string, 0, len(seen))
	for v := range seen {
		result = append(result, v)
	}

	sort.Strings(result)
	return result
}
