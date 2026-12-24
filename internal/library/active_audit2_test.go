package library

import "testing"

// Audit2 B2-03 bypasses: self-closing raw-text, external DTD, PUBLIC entity,
// abrupt comment closings.
func TestActiveScannerAudit2Bypasses(t *testing.T) {
	bad := []string{
		// R2-S3-01: repeated '<' tag-open reconsumption bypasses.
		`<<script>alert(1)</script>`,
		`<<img src=x onerror=alert(1)>`,
		`<<<svg/onload=alert(1)>`,
		`<html><head><style/></head><body><script>alert(1)</script></body></html>`,
		`<!DOCTYPE book SYSTEM "http://169.254.169.254/latest/meta-data/"><html><body>x</body></html>`,
		`<!DOCTYPE book [<!ENTITY x PUBLIC "-//X//EN" "http://evil.invalid/x">]><html><body>&x;</body></html>`,
		`<!ENTITY x SYSTEM "http://evil.invalid/x"><html><body>x</body></html>`,
		`<!ENTITY x PUBLIC "-//X//EN" "http://evil.invalid/x"><html><body>x</body></html>`,
		`<html><body><!--><script>alert(1)</script>--></body></html>`,
		`<html><body><!---><script>alert(1)</script>--></body></html>`,
		`<html><body><!-- x --!><script>alert(1)</script></body></html>`,
	}
	for _, s := range bad {
		if !containsActiveHTMLScript([]byte(s)) {
			t.Errorf("bypass not detected: %q", s)
		}
		// chunk-boundary invariance
		sc := newActiveContentScanner()
		for i := 0; i < len(s); i++ {
			sc.write([]byte{s[i]})
		}
		if !sc.active() {
			t.Errorf("bypass not detected bytewise: %q", s)
		}
	}
	good := []string{
		`<html><head><style>p{color:red}</style></head><body><p>hi</p></body></html>`,
		`<html><body><!-- normal comment --><p>hi</p></body></html>`,
		`<!DOCTYPE html><html><body><p>hi</p></body></html>`,
		`<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.1//EN" "http://www.w3.org/TR/xhtml11/DTD/xhtml11.dtd"><html><body><p>hi</p></body></html>`,
		`<!DOCTYPE ncx PUBLIC "-//NISO//DTD ncx 2005-1//EN" "http://www.daisy.org/z3986/2005/ncx-2005-1.dtd"><ncx/>`,
		`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd"><svg/>`,
		`<!DOCTYPE html><html><body><p>filesystem system publication public</p></body></html>`,
	}
	for _, s := range good {
		if containsActiveHTMLScript([]byte(s)) {
			t.Errorf("false positive: %q", s)
		}
	}
}
