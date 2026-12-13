package httpapi

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

// bookTitleHint feeds the detail-endpoint recovery search, so an opaque channel wrapper must
// yield no query at all instead of searching for the literal word "book" or a raw id token.
func TestBookTitleHintRejectsOpaqueChannelBookURLs(t *testing.T) {
	const tgURL = "http://book2api:8080/c/tg_soshu_shenqi/book?id=9d0b2114-35e5-4306-93f5-8e5d83d7954a%3Atsb_Y3_VILtmaqEI0XPc02vqevfq0htz5eVCDOb3aYO9"
	const zlibInner = "https://z-library.sk/book/ZODoAMXlvL/%E6%96%97%E7%BD%97%E5%A4%A7%E9%99%86.html"
	zlibURL := "http://book2api:8080/c/zlib/book?id=" + url.QueryEscape(zlibInner)

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"telegram opaque id", tgURL, ""},
		{"channel route leaf without id", "http://book2api:8080/c/tg_soshu_shenqi/book", ""},
		{"zlib wrapped title slug", zlibURL, "斗罗大陆"},
		{"identifier-only slug", "https://example.com/book/12345", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, bookTitleHint(tc.raw))
		})
	}
}
