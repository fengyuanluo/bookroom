package urlrule

import "testing"

func TestAuditSrvC_S6_09_AbsolutePreservesPlainURLWithCommaBrace(t *testing.T) {
	input := "https://example.com/list?filter=a,{b:1}&page=2"
	if got := Absolute("https://example.com/", input); got != input {
		t.Fatalf("Absolute mangled plain URL: want %q, got %q", input, got)
	}
	// Legitimate custom URL options still resolve relative base URL cleanly.
	custom := `/search,{"method":"POST","body":"k=1"}`
	want := `https://example.com/search,{"body":"k=1","method":"POST"}`
	if got := Absolute("https://example.com/", custom); got != want {
		t.Fatalf("Absolute broke valid custom URL: want %q, got %q", want, got)
	}
}
