package legado_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/store"
)

// F-11: expansion bomb is skipped, output stays bounded.
func TestFix2ReplaceRulesExpansionBounded(t *testing.T) {
	text := strings.Repeat("x", 100<<10)
	rules := []legado.ReplaceRule{{
		IsEnabled: true, IsRegex: true, ScopeContent: true,
		Pattern: "x", Replacement: strings.Repeat("y", 60<<10),
	}}
	out := legado.ApplyReplaceRules(text, rules, false, "")
	require.Equal(t, text, out, "oversized expansion must be skipped, not allocated")

	literal := []legado.ReplaceRule{{
		IsEnabled: true, ScopeContent: true,
		Pattern: "x", Replacement: strings.Repeat("y", 60<<10),
	}}
	require.Equal(t, text, legado.ApplyReplaceRules(text, literal, false, ""))
}

// F-11: normal rules still work, including backrefs; ctx cancels.
func TestFix2ReplaceRulesSemanticsAndContext(t *testing.T) {
	rules := []legado.ReplaceRule{
		{IsEnabled: true, IsRegex: true, ScopeContent: true, Pattern: `(\d+)`, Replacement: "[$1]"},
		{IsEnabled: true, ScopeContent: true, Pattern: "foo", Replacement: "bar"},
		{IsEnabled: false, ScopeContent: true, Pattern: "bar", Replacement: "baz"},
	}
	require.Equal(t, "a [12] bar", legado.ApplyReplaceRules("a 12 foo", rules, false, ""))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := legado.ApplyReplaceRulesContext(ctx, "a 12 foo", rules, false, "")
	require.Equal(t, "a 12 foo", out, "cancelled ctx must stop rule application")
}

// F-11: streaming regex replace matches regexp.ReplaceAll semantics for
// zero-width/empty patterns.
func TestFix2ReplaceRulesZeroWidthSemantics(t *testing.T) {
	regexRule := func(pattern, repl string) []legado.ReplaceRule {
		return []legado.ReplaceRule{{IsEnabled: true, IsRegex: true, ScopeContent: true, Pattern: pattern, Replacement: repl}}
	}
	// Empty patterns are skipped by rule validation; zero-width non-empty
	// patterns must still match regexp.ReplaceAll semantics.
	require.Equal(t, "XaXcX", legado.ApplyReplaceRules("abc", regexRule("b*", "X"), false, ""))
	require.Equal(t, "Xabc", legado.ApplyReplaceRules("abc", regexRule("^", "X"), false, ""))
}

// F-11: import bounds.
func TestFix2ParseReplaceRulesBounds(t *testing.T) {
	big := fmt.Sprintf(`[{"pattern":%q,"replacement":"x","isRegex":true,"isEnabled":true,"scopeContent":true}]`,
		strings.Repeat("a", 9000))
	_, err := legado.ParseReplaceRulesJSON([]byte(big))
	require.Error(t, err)
}

// F-29: persisted variables/cookies are bounded; login keys survive pruning.
func TestFix2UpdateSourceStateBounded(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fix2-state.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, nil)
	saved, err := repo.UpsertSource(ctx, legado.BookSource{
		BookSourceURL: "https://state.example.com", BookSourceName: "S",
		BookSourceType: legado.SourceTypeText, Enabled: true,
	}, false)
	require.NoError(t, err)

	vars := map[string]string{"loginInfo": `{"user":"alice"}`}
	for i := 0; i < 2000; i++ {
		vars[fmt.Sprintf("k%04d", i)] = strings.Repeat("v", 1024)
	}
	vars["huge"] = strings.Repeat("h", 300<<10)
	cookies := map[string]string{}
	for i := 0; i < 500; i++ {
		cookies[fmt.Sprintf("host%d.example.com", i)] = strings.Repeat("c", 1024)
	}
	require.NoError(t, repo.UpdateSourceState(ctx, saved.SourceID, legado.SourceState{
		Variables: vars, Cookies: cookies,
	}))
	got, err := repo.GetSource(ctx, saved.SourceID)
	require.NoError(t, err)
	require.LessOrEqual(t, len(got.Variables), 256)
	total := 0
	for k, v := range got.Variables {
		total += len(k) + len(v)
	}
	require.LessOrEqual(t, total, 512<<10)
	require.Contains(t, got.Variables["loginInfo"], "alice")
	require.NotContains(t, got.Variables, "huge")
	require.LessOrEqual(t, len(got.Cookies), 64)
	ctotal := 0
	for k, v := range got.Cookies {
		ctotal += len(k) + len(v)
	}
	require.LessOrEqual(t, ctotal, 64<<10)
}

// F-10: MainJS top level runs once per operation across chapter calls.
func TestFix2MainJSLoadedOncePerOperation(t *testing.T) {
	ctx := context.Background()
	eng := legado.NewEngine(nil)
	src := &legado.BookSource{
		SourceID: "src_mainjs_once", BookSourceURL: "https://mainjs.example.com",
		BookSourceName: "MainJS Once", BookSourceType: legado.SourceTypeText,
		Variables: map[string]string{},
		MainJS: `
			var __runs = (typeof __runs === "number" ? __runs : 0) + 1;
			function getContent(chapter, book, nextChapterUrl) {
				return "runs=" + __runs + " " + chapter.title;
			}
		`,
	}
	chapters := []legado.Chapter{
		{Title: "One", URL: "https://mainjs.example.com/ch/1"},
		{Title: "Two", URL: "https://mainjs.example.com/ch/2"},
		{Title: "Three", URL: "https://mainjs.example.com/ch/3"},
	}
	batch, err := eng.ChapterBatch(ctx, src, "https://mainjs.example.com/book/1", chapters)
	require.NoError(t, err)
	require.Len(t, batch, 3)
	for _, text := range batch {
		require.Contains(t, text, "runs=1")
	}
}
