package script

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

var (
	htmlNbspPattern      = regexp.MustCompile(`(&nbsp;)+`)
	htmlEspPattern       = regexp.MustCompile(`(&ensp;|&emsp;)`)
	htmlNoPrintPattern   = regexp.MustCompile("(&thinsp;|&zwnj;|&zwj;|\u2009|\u200C|\u200D)")
	htmlWrapPattern      = regexp.MustCompile(`</?(?:div|p|br|hr|h\d|article|dd|dl)[^>]*>`)
	htmlCommentPattern   = regexp.MustCompile(`<!--[^>]*-->`)
	htmlTagPattern       = regexp.MustCompile(`</?([a-zA-Z]+)[ >][^<>]*>|</?[a-zA-Z]+>`)
	htmlTagNamePattern   = regexp.MustCompile(`^</?([a-zA-Z]+)`)
	htmlIndent1Pattern   = regexp.MustCompile(`\s*\n+\s*`)
	htmlIndent2Pattern   = regexp.MustCompile(`^[\n\s]+`)
	htmlLastPattern      = regexp.MustCompile(`[\n\s]+$`)
	htmlImagePattern     = regexp.MustCompile(`(?i)<img[^>]*\ssrc\s*=\s*['"]([^'"{>]*\{(?:[^{}]|\{[^}>]+\})+\})['"][^>]*>|<img[^>]*\s(?:data-src|src)\s*=\s*['"]([^'">]+)['"][^>]*>|<img[^>]*\sdata-[^=>]*=\s*['"]([^'">]*)['"][^>]*>`)
	htmlURLParamPattern  = regexp.MustCompile(`\s*,\s*\{`)
	titleNumPattern      = regexp.MustCompile(`(第)(.+?)(章)`)
	whitespaceRunPattern = regexp.MustCompile(`\s+`)
)

func htmlFormatKeepImg(rawHTML string) string {
	text := htmlNbspPattern.ReplaceAllString(rawHTML, " ")
	text = htmlEspPattern.ReplaceAllString(text, " ")
	text = htmlNoPrintPattern.ReplaceAllString(text, "")
	text = htmlWrapPattern.ReplaceAllString(text, "\n")
	text = htmlCommentPattern.ReplaceAllString(text, "")
	text = htmlTagPattern.ReplaceAllStringFunc(text, func(tag string) string {
		name := htmlTagNamePattern.FindStringSubmatch(tag)
		if len(name) == 2 && strings.HasPrefix(strings.ToLower(name[1]), "img") {
			return tag
		}
		return ""
	})
	text = htmlIndent1Pattern.ReplaceAllString(text, "\n　　")
	text = htmlIndent2Pattern.ReplaceAllString(text, "　　")
	text = htmlLastPattern.ReplaceAllString(text, "")
	return htmlImagePattern.ReplaceAllStringFunc(text, func(tag string) string {
		groups := htmlImagePattern.FindStringSubmatch(tag)
		src := ""
		switch {
		case groups[1] != "":
			src = groups[1]
			if loc := htmlURLParamPattern.FindStringIndex(src); loc != nil {
				src = src[:loc[0]] + "," + src[loc[1]-1:]
			}
		case groups[2] != "":
			src = groups[2]
		default:
			src = groups[3]
		}
		return `<img src="` + src + `">`
	})
}

func toNumChapter(text string) string {
	match := titleNumPattern.FindStringSubmatchIndex(text)
	if match == nil {
		return text
	}
	number := stringToInt(text[match[4]:match[5]])
	return text[:match[0]] + "第" + strconv.Itoa(number) + "章" + text[match[1]:]
}

func stringToInt(text string) int {
	num := whitespaceRunPattern.ReplaceAllString(fullToHalf(text), "")
	if parsed, err := strconv.ParseInt(num, 10, 32); err == nil {
		return int(parsed)
	}
	return chineseNumToInt(num)
}

func fullToHalf(text string) string {
	return strings.Map(func(r rune) rune {
		if r == 12288 {
			return 32
		}
		if r >= 65281 && r <= 65374 {
			return r - 65248
		}
		return r
	}, text)
}

var chineseNumMap = func() map[rune]int {
	m := map[rune]int{}
	for i, r := range []rune("零一二三四五六七八九十") {
		m[r] = i
	}
	for i, r := range []rune("〇壹贰叁肆伍陆柒捌玖拾") {
		m[r] = i
	}
	m['两'] = 2
	m['百'], m['佰'] = 100, 100
	m['千'], m['仟'] = 1000, 1000
	m['万'] = 10000
	m['亿'] = 100000000
	return m
}()

func chineseNumToInt(text string) int {
	cn := []rune(text)
	result, tmp, billion := 0, 0, 0
	for i, r := range cn {
		value, ok := chineseNumMap[r]
		if !ok {
			return -1
		}
		switch {
		case value == 100000000:
			result += tmp
			result *= value
			billion = billion*100000000 + result
			result, tmp = 0, 0
		case value == 10000:
			result += tmp
			result *= value
			tmp = 0
		case value >= 10:
			if tmp == 0 {
				tmp = 1
			}
			result += value * tmp
			tmp = 0
		default:
			if i >= 2 && i == len(cn)-1 && chineseNumMap[cn[i-1]] > 10 {
				tmp = value * chineseNumMap[cn[i-1]] / 10
			} else {
				tmp = tmp*10 + value
			}
		}
	}
	return result + tmp + billion
}

func newJSURL(raw, base string) (map[string]any, error) {
	target, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(base) != "" {
		baseURL, err := url.Parse(strings.TrimSpace(base))
		if err != nil {
			return nil, err
		}
		target = baseURL.ResolveReference(target)
	}
	if target.Scheme == "" || target.Host == "" {
		return nil, fmt.Errorf("no protocol: %s", raw)
	}
	origin := target.Scheme + "://" + target.Hostname()
	if port := target.Port(); port != "" {
		origin += ":" + port
	}
	out := map[string]any{
		"host":     target.Hostname(),
		"origin":   origin,
		"pathname": target.EscapedPath(),
	}
	if target.RawQuery != "" || target.ForceQuery {
		params := map[string]string{}
		for _, part := range strings.Split(target.RawQuery, "&") {
			key, value, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			if decoded, err := url.QueryUnescape(value); err == nil {
				value = decoded
			}
			params[key] = value
		}
		out["searchParams"] = params
	} else {
		out["searchParams"] = nil
	}
	return out, nil
}

func isAbsURL(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func javaStringCompat(vm *goja.Runtime, value string) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("length", len([]rune(value)))
	_ = obj.Set("valueOf", func() string { return value })
	_ = obj.Set("toString", func() *goja.Object { return javaStringCompat(vm, value) })
	_ = obj.Set("replace", func(oldValue, newValue any) *goja.Object {
		return javaStringCompat(vm, strings.ReplaceAll(value, fmt.Sprint(oldValue), fmt.Sprint(newValue)))
	})
	_ = obj.Set("getBytes", func(charset ...any) []byte {
		cs := ""
		if len(charset) > 0 {
			cs = fmt.Sprint(charset[0])
		}
		return encodeStringBytes(value, cs)
	})
	_ = obj.Set("toLowerCase", func() string { return strings.ToLower(value) })
	_ = obj.Set("toUpperCase", func() *goja.Object { return javaStringCompat(vm, strings.ToUpper(value)) })
	_ = obj.Set("trim", func() *goja.Object { return javaStringCompat(vm, strings.TrimSpace(value)) })
	_ = obj.Set("split", func(sep any) []string { return strings.Split(value, fmt.Sprint(sep)) })
	return obj
}

func stringFromJavaValue(value any, charsetName string) string {
	if text, ok := value.(string); ok {
		return text
	}
	return decodeStringBytes(value, charsetName)
}

func androidBase64Encoding(flags int) *base64.Encoding {
	encoding := base64.StdEncoding
	if flags&8 != 0 {
		encoding = base64.URLEncoding
	}
	if flags&1 != 0 {
		encoding = encoding.WithPadding(base64.NoPadding)
	}
	return encoding
}

func decodeBase64Bytes(value string) []byte {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if decoded, err := encoding.DecodeString(value); err == nil {
			return decoded
		}
	}
	return nil
}

type javaByteArrayOutputStream struct {
	buf bytes.Buffer
	vm  *goja.Runtime
}

func (s *javaByteArrayOutputStream) write(call goja.FunctionCall) goja.Value {
	if len(call.Arguments) == 0 {
		return goja.Undefined()
	}
	data := bytesFromJSVMCtx(context.Background(), s.vm, call.Argument(0))
	off := 0
	length := len(data)
	if len(call.Arguments) >= 3 {
		off = max(0, int(call.Argument(1).ToInteger()))
		length = max(0, int(call.Argument(2).ToInteger()))
	} else if len(call.Arguments) == 2 {
		off = max(0, int(call.Argument(1).ToInteger()))
		length = len(data) - off
	}
	if off > len(data) {
		return goja.Undefined()
	}
	end := min(off+max(0, length), len(data))
	written := end - off
	if written <= 0 {
		return goja.Undefined()
	}
	if s.buf.Len()+written > maxJSAllocBytes {
		if s.vm != nil {
			throwRangeError(s.vm, "ByteArrayOutputStream allocation limit exceeded")
		}
		return goja.Undefined()
	}
	if s.vm != nil {
		chargeVMAlloc(s.vm, int64(written))
	}
	_, _ = s.buf.Write(data[off:end])
	return goja.Undefined()
}

func (s *javaByteArrayOutputStream) close()           {}
func (s *javaByteArrayOutputStream) String() string   { return s.buf.String() }
func (s *javaByteArrayOutputStream) ToString() string { return s.buf.String() }

type javaGZIPInputStream struct {
	data []byte
	pos  int
}

func newJavaGZIPInputStream(vm *goja.Runtime, input any) *javaGZIPInputStream {
	var data []byte
	if m, ok := input.(map[string]any); ok {
		data = bytesFromJSVMCtx(context.Background(), vm, m["data"])
	} else {
		data = bytesFromJSVMCtx(context.Background(), vm, input)
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return &javaGZIPInputStream{}
	}
	defer reader.Close()
	limit := int64(maxJSAllocBytes)
	decoded, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(decoded)) > limit {
		if vm != nil {
			throwRangeError(vm, "GZIPInputStream decompressed size exceeds allocation limit")
		}
		return &javaGZIPInputStream{}
	}
	if vm != nil && len(decoded) > 0 {
		chargeVMAlloc(vm, int64(len(decoded)))
	}
	return &javaGZIPInputStream{data: decoded}
}

func (s *javaGZIPInputStream) read(target goja.Value) int {
	buf := bytesFromJS(target)
	if len(buf) == 0 || s.pos >= len(s.data) {
		return -1
	}
	n := copy(buf, s.data[s.pos:])
	s.pos += n
	writeBytesToJSArray(target, buf[:n])
	return n
}

func (s *javaGZIPInputStream) close() {}
