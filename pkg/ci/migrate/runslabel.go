package migrate

import "strings"

// LabelClass categorizes a runs-on label.
type LabelClass int

const (
	LabelDepotNative       LabelClass = iota // depot-* prefixed labels
	LabelStandardGitHub                      // Standard GitHub-hosted runner labels
	LabelExpression                          // Dynamic expression labels containing ${{
	LabelNonstandard                         // Unknown/third-party labels
	LabelUnavailableGitHub                   // Standard GitHub-hosted labels with no Depot equivalent
)

// GitHubToDepotRunner maps standard GitHub runner labels to their Depot equivalents.
var GitHubToDepotRunner = map[string]string{
	"ubuntu-latest": "depot-ubuntu-latest",
	"ubuntu-24.04":  "depot-ubuntu-24.04",
	"ubuntu-22.04":  "depot-ubuntu-22.04",

	// GitHub's xlarge macOS runners are Apple silicon, like Depot's, and no larger, so they share a label.
	// From macOS 27, GitHub names its macOS runners after the Xcode version (xcode-27) instead of macos-27.
	"macos-latest":        "depot-macos-latest",
	"macos-latest-xlarge": "depot-macos-latest",
	"xcode-27":            "depot-macos-27",
	"xcode-27-xlarge":     "depot-macos-27",
	"macos-26":            "depot-macos-26",
	"macos-26-xlarge":     "depot-macos-26",
	"macos-15":            "depot-macos-15",
	"macos-15-xlarge":     "depot-macos-15",
}

// ClassifyLabel determines the category of a runs-on label.
func ClassifyLabel(label string) LabelClass {
	lower := strings.ToLower(strings.TrimSpace(label))
	if lower == "" {
		return LabelNonstandard
	}

	if strings.Contains(label, "${{") {
		return LabelExpression
	}

	if strings.HasPrefix(lower, "depot-") {
		return LabelDepotNative
	}

	if _, ok := GitHubToDepotRunner[lower]; ok {
		return LabelStandardGitHub
	}

	// Depot CI has no runner for Ubuntu 20.04 or the remaining macOS labels (macOS 14, Intel, newer Xcode versions). Keep
	// the label so the user picks one instead of silently changing the OS.
	if lower == "ubuntu-20.04" || strings.HasPrefix(lower, "macos-") || strings.HasPrefix(lower, "xcode-") {
		return LabelUnavailableGitHub
	}

	return LabelNonstandard
}

// MapLabel maps a runs-on label to its Depot equivalent.
// Returns the new label, whether it changed, and a reason string for the comment.
// A non-empty reason with changed == false means the label was kept but needs review.
func MapLabel(label string) (newLabel string, changed bool, reason string) {
	cls := ClassifyLabel(label)
	switch cls {
	case LabelDepotNative, LabelExpression:
		return label, false, ""
	case LabelStandardGitHub:
		lower := strings.ToLower(strings.TrimSpace(label))
		mapped := GitHubToDepotRunner[lower]
		return mapped, true, "Mapped standard GitHub runner to Depot equivalent."
	case LabelUnavailableGitHub:
		return label, false, "Depot CI has no equivalent runner; choose a supported Depot runner label."
	case LabelNonstandard:
		return "depot-ubuntu-latest", true, "Nonstandard GitHub runner label detected, changed to default Depot runner."
	default:
		return label, false, ""
	}
}
