package legado

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplacePlanConcurrentAndParity(t *testing.T) {
	rules := []ReplaceRule{
		{
			ID: "r1", Name: "literal", Pattern: "【广告】", Replacement: "",
			ScopeContent: true, IsEnabled: true, IsRegex: false,
		},
		{
			ID: "r2", Name: "re2-fast", Pattern: `\s*PS[：:].*$`, Replacement: "",
			ScopeContent: true, IsEnabled: true, IsRegex: true,
		},
		{
			ID: "r3", Name: "lookbehind-regexp2", Pattern: `(?<=第)(\d+)(?=章)`, Replacement: "[$1]",
			ScopeTitle: true, ScopeContent: true, IsEnabled: true, IsRegex: true, TimeoutMs: 80,
		},
		{
			ID: "r4", Name: "js-skipped", Pattern: `.*`, Replacement: "@js:result",
			ScopeContent: true, IsEnabled: true, IsRegex: true,
		},
		{
			ID: "r5", Name: "scoped-other", Pattern: `正文`, Replacement: "WRONG",
			Scope: "https://other.example.com", ScopeContent: true, IsEnabled: true, IsRegex: false,
		},
	}

	contentPlan := CompileReplacePlan(rules, false, "https://site.example.com/book/1")
	titlePlan := CompileReplacePlan(rules, true, "https://site.example.com/book/1")
	require.False(t, contentPlan.Empty())
	require.False(t, titlePlan.Empty())

	ctx := context.Background()
	const workers = 8
	const iters = 40
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				rawTitle := fmt.Sprintf("第%d章 标题", id*100+i)
				rawBody := fmt.Sprintf("第%d章 正文【广告】内容\nPS：求票", id*100+i)
				gotTitle := titlePlan.ApplyContext(ctx, rawTitle)
				wantTitle := ApplyReplaceRulesContext(ctx, rawTitle, rules, true, "https://site.example.com/book/1")
				assert.Equal(t, wantTitle, gotTitle)
				assert.Equal(t, fmt.Sprintf("第[%d]章 标题", id*100+i), gotTitle)

				gotBody := contentPlan.ApplyContext(ctx, rawBody)
				wantBody := ApplyReplaceRulesContext(ctx, rawBody, rules, false, "https://site.example.com/book/1")
				assert.Equal(t, wantBody, gotBody)
				assert.Equal(t, fmt.Sprintf("第[%d]章 正文内容", id*100+i), gotBody)
			}
		}(w)
	}
	wg.Wait()

	// Tight context deadline (<50ms) still executes cleanly without recompiling or panicking.
	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	got := contentPlan.ApplyContext(shortCtx, strings.Repeat("第12章 正文【广告】\n", 10))
	assert.Contains(t, got, "第[12]章 正文")
	assert.NotContains(t, got, "【广告】")
}
