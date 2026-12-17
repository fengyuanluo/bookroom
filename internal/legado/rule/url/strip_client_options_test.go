package urlrule

import (
	"testing"

	"bookroom/internal/legado/domain"
)

// F-21: client-supplied URLs lose every UrlOption.
func TestStripClientOptions(t *testing.T) {
	cases := map[string]string{
		`https://example.com/cover.jpg,{"js":"java.getCookie()","method":"POST","headers":{"X":"y"},"body":"x","bodyJs":"result","proxy":"http://127.0.0.1:1","dnsip":"127.0.0.1"}`: "https://example.com/cover.jpg",
		`https://example.com/book?id=1,{'js':'evil()'}`: "https://example.com/book?id=1",
		"https://example.com/plain?a=1,2":               "https://example.com/plain?a=1,2",
		"/relative/path,{\"js\":\"evil()\"}":            "/relative/path",
		"":                                              "",
	}
	for in, want := range cases {
		if got := StripClientOptions(in); got != want {
			t.Errorf("StripClientOptions(%q) = %q, want %q", in, got, want)
		}
	}
	if !HasClientOptions(`https://example.com/a,{"js":"x"}`) {
		t.Error("HasClientOptions should detect UrlOption suffix")
	}
	if HasClientOptions("https://example.com/a?x=1,2") {
		t.Error("HasClientOptions false positive on plain comma")
	}
	// Stripped URL builds a plain GET with no script evaluation.
	req, err := BuildRequest(t.Context(), StripClientOptions(`https://example.com/a,{"js":"evil()","method":"POST"}`), "", domain.FetchRequest{}, nil)
	if err != nil {
		t.Fatalf("BuildRequest stripped: %v", err)
	}
	if req.Method != "GET" || req.URL != "https://example.com/a" || req.BodyJS != "" {
		t.Errorf("stripped request = %+v", req)
	}
}
