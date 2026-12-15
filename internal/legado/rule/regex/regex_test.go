package regex_test

import (
	"context"
	"testing"

	"bookroom/internal/legado/rule/regex"
)

func TestReplaceFirstOnlyPreservesContextAndNoMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		input    string
		pattern  string
		repl     string
		first    bool
		expected string
	}{
		{
			name:     "std_first_only_replaces_match_only",
			input:    "abcbd",
			pattern:  "b",
			repl:     "X",
			first:    true,
			expected: "aXcbd",
		},
		{
			name:     "std_first_only_no_match_returns_input",
			input:    "abcbd",
			pattern:  "z",
			repl:     "X",
			first:    true,
			expected: "abcbd",
		},
		{
			name:     "re2_first_only_preserves_prefix_and_suffix",
			input:    "abcde",
			pattern:  `c(?=d)`,
			repl:     "X",
			first:    true,
			expected: "abXde",
		},
		{
			name:     "re2_first_only_no_match_returns_input",
			input:    "abcde",
			pattern:  `z(?=d)`,
			repl:     "X",
			first:    true,
			expected: "abcde",
		},
		{
			name:     "std_replace_all_keeps_working",
			input:    "abcbd",
			pattern:  "b",
			repl:     "X",
			first:    false,
			expected: "aXcXd",
		},
		{
			name:     "re2_replace_all_keeps_working",
			input:    "abcbd",
			pattern:  `b(?=.)`,
			repl:     "X",
			first:    false,
			expected: "aXcXd",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := regex.Replace(tc.input, tc.pattern, tc.repl, tc.first)
			if err != nil {
				t.Fatalf("Replace failed: %v", err)
			}
			if got != tc.expected {
				t.Fatalf("Replace(%q, %q, %q, %v) = %q, want %q", tc.input, tc.pattern, tc.repl, tc.first, got, tc.expected)
			}
		})
	}
}

func TestFindAllRespectsContextCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter := regex.NewWithContext(ctx, 1<<20)
	if _, err := adapter.Elements("abcabc", "a"); err == nil {
		t.Fatal("expected canceled context error")
	}
}
