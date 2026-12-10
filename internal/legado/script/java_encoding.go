package script

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

const (
	base64FlagNoPadding = 1
	base64FlagNoWrap    = 2
	base64FlagCRLF      = 4
	base64FlagURLSafe   = 8
)

func base64EncodeFlags(data []byte, flags int) string {
	enc := base64.StdEncoding
	if flags&base64FlagURLSafe != 0 {
		enc = base64.URLEncoding
	}
	if flags&base64FlagNoPadding != 0 {
		enc = enc.WithPadding(base64.NoPadding)
	}
	encoded := enc.EncodeToString(data)
	if flags&base64FlagNoWrap != 0 || encoded == "" {
		return encoded
	}
	newline := "\n"
	if flags&base64FlagCRLF != 0 {
		newline = "\r\n"
	}
	var b strings.Builder
	for len(encoded) > 76 {
		b.WriteString(encoded[:76])
		b.WriteString(newline)
		encoded = encoded[76:]
	}
	b.WriteString(encoded)
	b.WriteString(newline)
	return b.String()
}

func base64DecodeLenient(text string) []byte {
	text = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', ' ', '\t':
			return -1
		case '-':
			return '+'
		case '_':
			return '/'
		}
		return r
	}, text)
	text = strings.TrimRight(text, "=")
	decoded, err := base64.RawStdEncoding.DecodeString(text)
	if err != nil {
		return nil
	}
	return decoded
}

func decodeCharset(data []byte, charsetName string) (string, error) {
	charsetName = normalizeCharsetName(charsetName)
	if strings.EqualFold(charsetName, "utf-8") || strings.EqualFold(charsetName, "utf8") {
		return string(data), nil
	}
	if isASCIISupersetCharset(charsetName) && isASCIIBytes(data) {
		return string(data), nil
	}
	enc, err := htmlindex.Get(charsetName)
	if err != nil {
		return "", fmt.Errorf("unsupported charset %s", charsetName)
	}
	decoded, err := enc.NewDecoder().Bytes(data)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func isASCIISupersetCharset(charsetName string) bool {
	switch strings.ToLower(charsetName) {
	case "windows-1252", "iso-8859-1", "latin1", "us-ascii", "ascii":
		return true
	default:
		return false
	}
}

func isASCIIBytes(data []byte) bool {
	i := 0
	for ; i+8 <= len(data); i += 8 {
		if binary.LittleEndian.Uint64(data[i:])&0x8080808080808080 != 0 {
			return false
		}
	}
	for ; i < len(data); i++ {
		if data[i] >= 0x80 {
			return false
		}
	}
	return true
}

func encodeCharset(text, charsetName string) ([]byte, error) {
	charsetName = normalizeCharsetName(charsetName)
	if strings.EqualFold(charsetName, "utf-8") || strings.EqualFold(charsetName, "utf8") {
		return []byte(text), nil
	}
	enc, err := htmlindex.Get(charsetName)
	if err != nil {
		return nil, fmt.Errorf("unsupported charset %s", charsetName)
	}
	return enc.NewEncoder().Bytes([]byte(text))
}

func normalizeCharsetName(charsetName string) string {
	charsetName = strings.TrimSpace(strings.ReplaceAll(charsetName, "_", "-"))
	if charsetName == "" {
		return "UTF-8"
	}
	return charsetName
}

func decodeStringBytes(value any, charsetName string) string {
	data := bytesFromJS(value)
	s, err := decodeCharset(data, charsetName)
	if err != nil {
		return string(data)
	}
	return s
}

func encodeStringBytes(value, charsetName string) []byte {
	b, err := encodeCharset(value, charsetName)
	if err != nil {
		return []byte(value)
	}
	return b
}

func md5Encode16(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])[8:24]
}

func randomUUIDString() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		return fmt.Sprintf("00000000-0000-4000-8000-%012x", now&0xffffffffffff)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func timeFormat(value any) string {
	t, ok := coerceTimeValue(value)
	if !ok {
		return ""
	}
	return t.Local().Format("2006/01/02 15:04")
}

func coerceTimeValue(value any) (time.Time, bool) {
	switch v := value.(type) {
	case time.Time:
		return v, true
	case *time.Time:
		if v != nil {
			return *v, true
		}
	case int64:
		return unixGuess(v), true
	case int:
		return unixGuess(int64(v)), true
	case float64:
		return unixGuess(int64(v)), true
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return time.Time{}, false
		}
		if num, err := strconv.ParseInt(v, 10, 64); err == nil {
			return unixGuess(num), true
		}
	}
	return time.Time{}, false
}

func unixGuess(value int64) time.Time {
	if value > 1_000_000_000_000 {
		return time.UnixMilli(value)
	}
	return time.Unix(value, 0)
}

func javaTimeLayout(pattern string) string {
	return strings.NewReplacer(
		"yyyy", "2006", "MM", "01", "dd", "02",
		"HH", "15", "hh", "03", "mm", "04", "ss", "05",
	).Replace(pattern)
}
