// Package zhconv provides thread-safe lazy OpenCC Simplified/Traditional Chinese conversion.
package zhconv

import (
	"sync"

	"github.com/liuzl/gocc"
)

var (
	t2sOnce sync.Once
	t2sConv *gocc.OpenCC

	s2tOnce sync.Once
	s2tConv *gocc.OpenCC
)

func converter(mode string) *gocc.OpenCC {
	switch mode {
	case "t2s":
		t2sOnce.Do(func() {
			t2sConv, _ = gocc.New("t2s")
		})
		return t2sConv
	case "s2t":
		s2tOnce.Do(func() {
			s2tConv, _ = gocc.New("s2t")
		})
		return s2tConv
	default:
		return nil
	}
}

// Convert translates text between Simplified and Traditional Chinese using mode ("t2s" or "s2t").
// Unknown modes, empty inputs, or conversion errors return text unchanged.
func Convert(mode, text string) string {
	if text == "" {
		return text
	}
	cc := converter(mode)
	if cc == nil {
		return text
	}
	out, err := cc.Convert(text)
	if err != nil {
		return text
	}
	return out
}
