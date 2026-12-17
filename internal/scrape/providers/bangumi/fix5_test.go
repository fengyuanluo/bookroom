package bangumi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

// F-37: search requests a bounded page and caps converted results.
func TestBangumiSearchLimit(t *testing.T) {
	var gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		var sb strings.Builder
		sb.WriteString(`{"data":[`)
		for i := 0; i < 50; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"id":%d,"name":"n%d"}`, i+1, i)
		}
		sb.WriteString(`]}`)
		fmt.Fprint(w, sb.String())
	}))
	defer srv.Close()
	p := New(true, srv.URL, "")
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)
	cands, err := p.Search(context.Background(), scrape.Query{Title: "x"})
	require.NoError(t, err)
	assert.Equal(t, "20", gotLimit)
	assert.Len(t, cands, 20)
}
