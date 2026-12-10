package httpapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLegadoRuleSubTrustPartialBatchImportAndTruncated400 covers Round 3 Item #18:
//   - Admin explicitly setting isTrusted=false on a trusted-host RuleSub is respected (never overwritten to true)
//   - Batch source import parses element-by-element, saving valid rules while returning per-item errors
//   - Oversized invalid 400 request bodies are truncated in error responses (never echoed verbatim)
func TestLegadoRuleSubTrustPartialBatchImportAndTruncated400(t *testing.T) {
	e := newEnv(t, envOptions{trustedHosts: []string{"trusted.internal:8080"}})

	// 1. Explicit isTrusted=false on a trusted host MUST stay false.
	var subFalse struct {
		ID        string `json:"id"`
		IsTrusted bool   `json:"isTrusted"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/rule-subs", e.admin, map[string]any{
		"name":      "Untrusted Even On Trusted Host",
		"url":       "http://trusted.internal:8080/sources.json",
		"isTrusted": false,
	}), http.StatusCreated, &subFalse)
	require.False(t, subFalse.IsTrusted, "explicit isTrusted=false must not be overridden by trustedHosts")

	// Explicit isTrusted=true on a trusted host succeeds.
	var subTrue struct {
		ID        string `json:"id"`
		IsTrusted bool   `json:"isTrusted"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/rule-subs", e.admin, map[string]any{
		"name":      "Trusted On Trusted Host",
		"url":       "http://trusted.internal:8080/sources2.json",
		"isTrusted": true,
	}), http.StatusCreated, &subTrue)
	require.True(t, subTrue.IsTrusted)

	// 2. Partial batch import: 2 valid sources + 2 invalid sources (missing URL & unsupported audio type=1).
	batchRaw := `[
		{"bookSourceName":"Valid Text","bookSourceUrl":"https://valid-text.example.com","bookSourceType":0,"enabled":true},
		{"bookSourceName":"Broken Type","bookSourceUrl":"https://audio.example.com","bookSourceType":1,"enabled":true},
		{"bookSourceName":"Missing URL","bookSourceType":0,"enabled":true},
		{"bookSourceName":"Valid File","bookSourceUrl":"https://valid-file.example.com","bookSourceType":3,"enabled":true}
	]`
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/legado/sources", strings.NewReader(batchRaw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(respBody))

	var importResp struct {
		Imported int `json:"imported"`
		Failed   int `json:"failed"`
		Errors   []struct {
			Index int    `json:"index"`
			Name  string `json:"name"`
			Error string `json:"error"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(respBody, &importResp))
	require.Equal(t, 2, importResp.Imported, "valid sources must still be imported despite invalid siblings")
	require.Equal(t, 2, importResp.Failed)
	require.Len(t, importResp.Errors, 2)
	require.Equal(t, 1, importResp.Errors[0].Index)
	require.Equal(t, 2, importResp.Errors[1].Index)

	// 3. Large invalid 400 request body (~400KB) MUST NOT be echoed back in full.
	hugeInvalid := bytes.Repeat([]byte(`{"bad":"`+strings.Repeat("X", 1024)+`"`), 400)
	badReq, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/legado/rule-subs", bytes.NewReader(hugeInvalid))
	require.NoError(t, err)
	badReq.Header.Set("Authorization", "Bearer "+e.admin)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	require.NoError(t, err)
	badBody, err := io.ReadAll(badResp.Body)
	require.NoError(t, badResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, badResp.StatusCode)
	require.Less(t, len(badBody), 2048, "400 error response must truncate details instead of echoing 400KB request body")
}
