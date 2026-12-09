package suppress

import "testing"

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"**", "anything/at/all.go", true},
		{"**", "", true},
		{globLegacyStar, "internal/legacy/foo.go", true},
		{globLegacyStar, "internal/legacy/sub/bar.go", true},
		{globLegacyStar, "internal/other/foo.go", false},
		{globCmdStar, "cmd/fo/main.go", true},
		{globCmdStar, "pkg/cmd/foo.go", false},
		{"*.go", "main.go", true},
		{"*.go", "pkg/main.go", false},
		{"pkg/*/foo.go", "pkg/bar/foo.go", true},
		{"pkg/*/foo.go", "pkg/bar/baz/foo.go", false},
		{"exact.go", "exact.go", true},
		{"exact.go", "exact.gox", false},
		{"a?c", "abc", true},
		{"a?c", "a/c", false},
	}
	for _, tc := range cases {
		if got := matchGlob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestSuppressionMatches(t *testing.T) {
	anyPath := Suppression{RuleID: "SA1019", Glob: "**"}
	legacy := Suppression{RuleID: ruleG115, Glob: globLegacyStar}

	if !anyPath.Matches("SA1019", "anywhere/file.go") {
		t.Error("SA1019 anywhere: want match")
	}
	if !legacy.Matches(ruleG115, "internal/legacy/x.go") {
		t.Error("G115 legacy: want match")
	}
	if legacy.Matches(ruleG115, "internal/modern/x.go") {
		t.Error("G115 modern: want no match")
	}
	if anyPath.Matches("UNKNOWN", "x.go") {
		t.Error("UNKNOWN rule: want no match")
	}
}
