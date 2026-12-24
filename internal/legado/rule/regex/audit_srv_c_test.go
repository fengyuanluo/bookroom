package regex

import "testing"

func TestAuditSrvC_S6_10_StdRegexReplaceExpandsBackrefs(t *testing.T) {
	got, err := Replace("foobar", "(foo)(bar)", "$2$1", false)
	if err != nil || got != "barfoo" {
		t.Fatalf("Replace backref failed: got=%q err=%v", got, err)
	}
	gotFirst, err := Replace("ab ab", "(a)(b)", "$2$1", true)
	if err != nil || gotFirst != "ba ab" {
		t.Fatalf("Replace firstOnly backref failed: got=%q err=%v", gotFirst, err)
	}
}
