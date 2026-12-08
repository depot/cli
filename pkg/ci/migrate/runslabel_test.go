package migrate

import "testing"

func TestClassifyLabel(t *testing.T) {
	tests := []struct {
		label string
		want  LabelClass
	}{
		// Depot native
		{"depot-ubuntu-latest", LabelDepotNative},
		{"depot-ubuntu-22.04", LabelDepotNative},
		{"Depot-Ubuntu-Latest", LabelDepotNative},

		// Standard GitHub
		{"ubuntu-latest", LabelStandardGitHub},
		{"ubuntu-24.04", LabelStandardGitHub},
		{"ubuntu-22.04", LabelStandardGitHub},
		{"ubuntu-20.04", LabelUnavailableGitHub},
		{" Ubuntu-20.04 ", LabelUnavailableGitHub},
		{"Ubuntu-Latest", LabelStandardGitHub},
		{"macos-latest", LabelStandardGitHub},
		{"macOS-15", LabelStandardGitHub},
		{"macos-26-xlarge", LabelStandardGitHub},
		{"macos-14", LabelUnavailableGitHub},
		{"macos-13", LabelUnavailableGitHub},
		{"macos-15-intel", LabelUnavailableGitHub},
		{"macos-latest-large", LabelUnavailableGitHub},
		{"xcode-27", LabelStandardGitHub},
		{"Xcode-27-xlarge", LabelStandardGitHub},
		{"macos-27", LabelUnavailableGitHub},
		{"xcode-27-intel", LabelUnavailableGitHub},
		{"xcode-28", LabelUnavailableGitHub},

		// Expression
		{"${{ matrix.os }}", LabelExpression},
		{"${{ inputs.runner }}", LabelExpression},

		// Nonstandard
		{"self-hosted", LabelNonstandard},
		{"blacksmith-4vcpu-ubuntu-2204", LabelNonstandard},
		{"buildjet-4vcpu-ubuntu-2204", LabelNonstandard},
		{"windows-latest", LabelNonstandard},
		{"custom-runner", LabelNonstandard},
		{"", LabelNonstandard},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			got := ClassifyLabel(tt.label)
			if got != tt.want {
				t.Errorf("ClassifyLabel(%q) = %d, want %d", tt.label, got, tt.want)
			}
		})
	}
}

func TestMapLabel(t *testing.T) {
	tests := []struct {
		label      string
		wantLabel  string
		wantChange bool
		wantReason bool // just check non-empty
	}{
		// Depot native — no change
		{"depot-ubuntu-latest", "depot-ubuntu-latest", false, false},
		// Standard GitHub — mapped
		{"ubuntu-latest", "depot-ubuntu-latest", true, true},
		{"ubuntu-22.04", "depot-ubuntu-22.04", true, true},
		{"ubuntu-24.04", "depot-ubuntu-24.04", true, true},
		{"macos-latest", "depot-macos-latest", true, true},
		{"macos-latest-xlarge", "depot-macos-latest", true, true},
		{"macos-26", "depot-macos-26", true, true},
		{"macos-15", "depot-macos-15", true, true},
		{"macos-15-xlarge", "depot-macos-15", true, true},
		{"xcode-27", "depot-macos-27", true, true},
		{"xcode-27-xlarge", "depot-macos-27", true, true},

		// Standard GitHub without a Depot runner — kept, with a review note
		{"ubuntu-20.04", "ubuntu-20.04", false, true},
		{"macos-14", "macos-14", false, true},
		{"macos-13", "macos-13", false, true},
		{"macos-15-intel", "macos-15-intel", false, true},
		{"xcode-28", "xcode-28", false, true},

		// Expression — no change
		{"${{ matrix.os }}", "${{ matrix.os }}", false, false},

		// Nonstandard — default depot label
		{"blacksmith-4vcpu-ubuntu-2204", "depot-ubuntu-latest", true, true},
		{"self-hosted", "depot-ubuntu-latest", true, true},
		{"custom-runner", "depot-ubuntu-latest", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			newLabel, changed, reason := MapLabel(tt.label)
			if newLabel != tt.wantLabel {
				t.Errorf("MapLabel(%q) label = %q, want %q", tt.label, newLabel, tt.wantLabel)
			}
			if changed != tt.wantChange {
				t.Errorf("MapLabel(%q) changed = %v, want %v", tt.label, changed, tt.wantChange)
			}
			if tt.wantReason && reason == "" {
				t.Errorf("MapLabel(%q) reason is empty, want non-empty", tt.label)
			}
			if !tt.wantReason && reason != "" {
				t.Errorf("MapLabel(%q) reason = %q, want empty", tt.label, reason)
			}
		})
	}
}
