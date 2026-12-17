package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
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
		var prob struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &prob); err != nil {
			t.Errorf("%v: problem body not JSON: %v", tc.err, err)
		} else if prob.Code == "" {
			t.Errorf("%v: missing problem code", tc.err)
		}
	}
}

// Code mapping for statuses removed from the ProblemCode enum must produce valid existing codes.
func TestProblemCodeMappingStaysWithinEnum(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{apperr.New(http.StatusMethodNotAllowed, "method-not-allowed", "method not allowed"), string(api.ProblemCodeBadRequest)},
		{apperr.New(http.StatusServiceUnavailable, "unavailable", "down"), string(api.ProblemCodeUpstreamError)},
		{apperr.New(http.StatusGone, "gone", "gone"), string(api.ProblemCodeNotFound)},
		{apperr.New(http.StatusServiceUnavailable, "worker-closed", "closed"), string(api.ProblemCodeUpstreamError)},
	}
	for _, tc := range cases {
		ae, _ := apperr.As(tc.err)
		got := problemCode(ae)
		if string(got) != tc.code {
			t.Errorf("%v: code=%q want %q", tc.err, got, tc.code)
		}
		if !got.Valid() {
			t.Errorf("%v: code %q is not in the OpenAPI enum", tc.err, got)
		}
	}
}
