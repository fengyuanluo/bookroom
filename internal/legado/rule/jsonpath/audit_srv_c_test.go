package jsonpath

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAuditSrvC_S6_10_RegexOperatorHonorsContextDeadline(t *testing.T) {
	type item struct {
		Title string `json:"title"`
	}
	items := make([]item, 40)
	bad := strings.Repeat("a", 28) + "!"
	for i := range items {
		items[i] = item{Title: bad}
	}
	raw, _ := json.Marshal(items)
	ad, err := New(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _ = ad.StringsCtx(ctx, `$[?(@.title =~ /(?=(a+)+$)/)]`)
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("JSONPath =~ ignored context timeout: elapsed=%v", elapsed)
	}
}
