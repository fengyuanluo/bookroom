package httpapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The handler-level clamp is independent of the env clamp: Deps values are normalized here so
// an out-of-range operator setting can never spawn an unbounded goroutine pool.
func TestImportConcurrencyResolution(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 16},
		{-5, 1},
		{1, 1},
		{4, 4},
		{16, 16},
		{24, 24},
		{64, 64},
		{65, 64},
		{1000, 64},
	}
	for _, tc := range cases {
		s := &Server{Deps: Deps{DiscoverImportConcurrency: tc.in}}
		assert.Equal(t, tc.want, s.importConcurrency(), "DiscoverImportConcurrency=%d", tc.in)
	}
}
