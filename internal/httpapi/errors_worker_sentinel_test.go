package httpapi

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"bookroom/internal/legadoworker"
)

// Cross-group supplement: worker sentinel errors map to problem+json
// statuses instead of falling through to 500 (F-06/F-30/F-19).
func TestRenderErrorWorkerSentinels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("rpc: %w", legadoworker.ErrWorkerBusy), http.StatusTooManyRequests},
		{fmt.Errorf("rpc: %w", legadoworker.ErrRequestTooLarge), http.StatusRequestEntityTooLarge},
		{fmt.Errorf("rpc: %w", legadoworker.ErrResponseTooLarge), http.StatusRequestEntityTooLarge},
		{fmt.Errorf("rpc: %w", legadoworker.ErrWorkerClosed), http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/discover/search", nil)
		s := &Server{}
		s.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
		s.renderError(c, tc.err)
		if rec.Code != tc.want {
			t.Errorf("%v: status=%d want %d body=%s", tc.err, rec.Code, tc.want, rec.Body.String())
		}
		if tc.want == http.StatusTooManyRequests && rec.Header().Get("Retry-After") == "" {
			t.Errorf("worker busy must carry Retry-After")
		}
	}
}
