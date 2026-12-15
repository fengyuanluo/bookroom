package urlrule_test

import (
	"context"
	"testing"

	"bookroom/internal/legado/domain"
	urlrule "bookroom/internal/legado/rule/url"
)

// Chapter fetches seed FetchRequest.Retry, so BuildRequest must preserve it unless the source's
// url option `retry` explicitly overrides it.
func TestBuildRequestRetryPrecedence(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"base preserved", "http://example.com/chapter/1", 2},
		{"option overrides", `http://example.com/chapter/1,{"retry":5}`, 5},
		{"option can disable", `http://example.com/chapter/1,{"retry":0}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := urlrule.BuildRequest(ctx, tc.raw, "", domain.FetchRequest{Retry: 2}, nil)
			if err != nil {
				t.Fatalf("BuildRequest: %v", err)
			}
			if req.Retry != tc.want {
				t.Fatalf("Retry = %d, want %d", req.Retry, tc.want)
			}
		})
	}
}
