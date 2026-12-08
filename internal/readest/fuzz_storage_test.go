package readest

import (
	"net/url"
	"strings"
	"testing"
)

func FuzzSafeObjectKeyName(f *testing.F) {
	f.Add("Readest/Books/0123456789abcdef0123456789abcdef/book.epub")
	f.Add("Readest/Books/0123456789abcdef0123456789abcdef/cover.png")
	f.Add("Readest/Fonts/a&b+c.ttf")
	f.Add("../etc/passwd")
	f.Add("%2e%2e%2fsecret")
	f.Add("%252e%252e/x")
	f.Add(`foo\bar`)
	f.Add("foo\x00bar")
	f.Add("/leading")
	f.Add("a//b")
	f.Add("a/./b")
	f.Add("%zz")
	f.Add("")

	f.Fuzz(func(t *testing.T, name string) {
		_, _ = classify(name)
		if !SafeObjectKeyName(name) {
			return
		}
		decoded, err := url.PathUnescape(name)
		if err != nil {
			t.Fatalf("SafeObjectKeyName accepted invalid percent escape %q: %v", name, err)
		}
		for _, form := range []string{name, decoded} {
			if form == "" || strings.ContainsAny(form, "\\\x00") || strings.HasPrefix(form, "/") {
				t.Fatalf("SafeObjectKeyName accepted unsafe form %q (raw %q)", form, name)
			}
			for _, seg := range strings.Split(form, "/") {
				if seg == "" || seg == "." || seg == ".." {
					t.Fatalf("SafeObjectKeyName accepted traversal/empty segment %q in %q (raw %q)", seg, form, name)
				}
			}
		}
	})
}
