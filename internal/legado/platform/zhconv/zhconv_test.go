package zhconv_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado/platform/zhconv"
)

func TestConvertModesAndConcurrency(t *testing.T) {
	require.Equal(t, "", zhconv.Convert("t2s", ""))
	require.Equal(t, "简体", zhconv.Convert("unknown", "简体"))
	require.Equal(t, "繁體", zhconv.Convert("s2t", "繁体"))
	require.Equal(t, "简体", zhconv.Convert("t2s", "簡體"))

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			require.Equal(t, "图书馆", zhconv.Convert("t2s", "圖書館"))
			require.Equal(t, "圖書館", zhconv.Convert("s2t", "图书馆"))
		}()
	}
	wg.Wait()
}
