package redact_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/platform/redact"
)

func TestStringRedactsInlineHeadersCookiesAndSecrets(t *testing.T) {
	cases := []struct {
		name  string
		input string
		leaks []string
	}{
		{
			name:  "cookie header",
			input: "failed request Cookie: remix_userid=12345; remix_userkey=supersecretkey99",
			leaks: []string{"12345", "supersecretkey99"},
		},
		{
			name:  "set-cookie header",
			input: "Set-Cookie: sessionid=abc987xyz; HttpOnly",
			leaks: []string{"abc987xyz"},
		},
		{
			name:  "admin and auth headers",
			input: "headers X-Admin-Key: secret-admin-token, X-Auth-Token=tok-xyz Authorization: Bearer eyJsecret",
			leaks: []string{"secret-admin-token", "tok-xyz", "eyJsecret"},
		},
		{
			name:  "kv and json credential secrets",
			input: `err remix_userkey=rk_secret_1 gotd_session_b64=gs_secret_2 {"session_b64":"sb_secret_3","cookie_raw":"cr_secret_4"}`,
			leaks: []string{"rk_secret_1", "gs_secret_2", "sb_secret_3", "cr_secret_4"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := redact.String(tc.input)
			require.Contains(t, out, redact.Placeholder)
			for _, leak := range tc.leaks {
				require.NotContains(t, out, leak)
			}
		})
	}
}
