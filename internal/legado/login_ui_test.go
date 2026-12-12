package legado_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

func TestLoginUILenientLiteralAndUnsupported(t *testing.T) {
	ctx := context.Background()
	eng := newLoopbackTestEngine()

	cases := []struct {
		name    string
		src     legado.BookSource
		rows    int
		unsup   bool
		loginID string
		msg     bool
	}{
		{
			name: "js_object_literal_unquoted_keys_trailing_comma",
			src: legado.BookSource{
				SourceID: "src_lit", BookSourceURL: "https://lit.example.com",
				LoginUI: `[ { name: "账号", type: "text" }, { name: "密码", type: "password" }, ]`,
			},
			rows: 2,
		},
		{
			name: "bare_login_url",
			src: legado.BookSource{
				SourceID: "src_url", BookSourceURL: "https://url.example.com",
				LoginUI: "http://m.elkoparts.com/login.php",
			},
			unsup:   true,
			loginID: "http://m.elkoparts.com/login.php",
			msg:     true,
		},
		{
			name: "login_url_field_only",
			src: legado.BookSource{
				SourceID: "src_url_field", BookSourceURL: "https://url2.example.com",
				LoginURL: "https://url2.example.com/login",
			},
			unsup:   true,
			loginID: "https://url2.example.com/login",
			msg:     true,
		},
		{
			name: "unparseable_garbage",
			src: legado.BookSource{
				SourceID: "src_bad", BookSourceURL: "https://bad.example.com",
				LoginUI: "%%%%",
			},
			unsup: true,
			msg:   true,
		},
		{
			name: "captcha_image_row",
			src: legado.BookSource{
				SourceID: "src_captcha", BookSourceURL: "https://captcha.example.com",
				LoginUI: `[{"type":"image","name":"验证码"}]`,
			},
			rows:  1,
			unsup: true,
			msg:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.src
			res, err := eng.LoginUI(ctx, &src)
			require.NoError(t, err, "unsupported login UIs must never surface as an error")
			require.Len(t, res.Rows, tc.rows)
			require.Equal(t, tc.unsup, res.Unsupported)
			require.Equal(t, tc.loginID, res.LoginURL)
			require.Equal(t, tc.msg, res.Message != "")
		})
	}
}
