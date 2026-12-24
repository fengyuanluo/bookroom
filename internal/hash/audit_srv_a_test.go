package hash_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/hash"
)

func TestAuditSrvA_S3_17_PartialMD5ShortReadAndNonRegular(t *testing.T) {
	short := []byte("only-10-by")
	_, err := hash.PartialMD5(bytes.NewReader(short), 2048)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// Directory is not a regular file.
	_, _, err = hash.PartialMD5File(t.TempDir())
	require.Error(t, err)
}
