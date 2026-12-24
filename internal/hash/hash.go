// Package hash provides canonical physical book file identity hashing
// (KOReader/Readest-compatible PartialMD5), hash/work ID validators, and
// primary-edition format priority ordering.
package hash

import (
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"bookroom/internal/model"
)

// PartialMD5 computes the book file identity shared by KOReader (util.partialMD5),
// Readest (utils/md5.ts), and BookRoom: MD5 over 1 KiB samples at offsets 1024<<(2i)
// for i = -1..10 (with i = -1 sampling offset 0).
func PartialMD5(r io.ReaderAt, size int64) (string, error) {
	if r == nil {
		return "", errors.New("hash: nil ReaderAt")
	}
	if size < 0 {
		return "", errors.New("hash: negative file size")
	}
	h := md5.New()
	buf := make([]byte, 1024)
	for i := -1; i <= 10; i++ {
		var off int64
		if i >= 0 {
			off = 1024 << (2 * i)
		}
		if off >= size {
			break
		}
		want := min(int64(1024), size-off)
		n, err := r.ReadAt(buf[:want], off)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if n < int(want) {
			return "", io.ErrUnexpectedEOF
		}
		h.Write(buf[:n])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PartialMD5File computes PartialMD5 and byte size for the file at path.
func PartialMD5File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() {
		return "", 0, errors.New("hash: not a regular file")
	}
	sum, err := PartialMD5(f, st.Size())
	return sum, st.Size(), err
}

// IsValidBookHash reports whether s is a canonical 32-character lowercase hex partialMD5.
func IsValidBookHash(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsValidWorkID reports whether s matches `^wk_[0-9a-f]{32}$`.
func IsValidWorkID(s string) bool {
	return len(s) == 35 && strings.HasPrefix(s, "wk_") && IsValidBookHash(s[3:])
}

var formatPriorityOrder = []model.BookFormat{
	model.BookFormatEPUB,
	model.BookFormatAZW3,
	model.BookFormatMOBI,
	model.BookFormatAZW,
	model.BookFormatFB2,
	model.BookFormatFBZ,
	model.BookFormatCBZ,
	model.BookFormatPDF,
	model.BookFormatTXT,
	model.BookFormatMD,
	model.BookFormatCBR,
}

var formatPriorityRank = func() map[model.BookFormat]int {
	m := make(map[model.BookFormat]int, len(formatPriorityOrder))
	for i, f := range formatPriorityOrder {
		m[f] = i
	}
	return m
}()

func FormatPriorityTable() []model.BookFormat {
	return slices.Clone(formatPriorityOrder)
}

func FormatPriority(f model.BookFormat) int {
	norm := model.BookFormat(strings.ToUpper(strings.TrimSpace(string(f))))
	if rank, ok := formatPriorityRank[norm]; ok {
		return rank
	}
	return 100
}

func CompareFormats(a, b model.BookFormat) int {
	return cmp.Compare(FormatPriority(a), FormatPriority(b))
}
