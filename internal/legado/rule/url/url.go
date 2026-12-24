package urlrule

import (
	"encoding/json"
	"net/url"
	"strings"
)

type CustomURL struct {
	URL       string
	Attribute map[string]any
}

func ParseCustom(raw string) CustomURL {
	raw = trimControlSpace(raw)
	base, attrRaw, ok := splitAttribute(raw)
	out := CustomURL{URL: trimControlSpace(base), Attribute: map[string]any{}}
	if !ok {
		return out
	}
	if objectPrefix, ok := firstJSONObject(attrRaw); ok {
		attrRaw = objectPrefix
	}
	out.Attribute = ParseAttributeObject(attrRaw)
	return out
}

// ParseSingleCustom parses raw as a single Legado custom URL (`url,{...}`) only when
// the base URL contains no line breaks and the JSON attribute object consumes the
// entire remainder of raw. Multi-line lists of URLs return ok=false so callers do
// not silently drop entries after the first custom URL.
func ParseSingleCustom(raw string) (CustomURL, bool) {
	raw = trimControlSpace(raw)
	base, attrRaw, ok := splitAttribute(raw)
	if !ok || strings.ContainsAny(base, "\r\n") {
		return CustomURL{}, false
	}
	attrRaw = strings.TrimSpace(attrRaw)
	obj, ok := firstJSONObject(attrRaw)
	if !ok || trimControlSpace(attrRaw[len(obj):]) != "" {
		return CustomURL{}, false
	}
	attr := ParseAttributeObject(obj)
	if len(attr) == 0 {
		return CustomURL{}, false
	}
	return CustomURL{URL: trimControlSpace(base), Attribute: attr}, true
}

func ParseHeaderObject(raw string) map[string]any {
	out := map[string]any{}
	if headers, ok := parseOrderedObject(raw); ok {
		return headers
	}
	loose := normalizeLooseAttributeJSON(raw)
	if loose != raw {
		if headers, ok := parseOrderedObject(loose); ok {
			return headers
		}
	}
	return out
}

func parseOrderedObject(raw string) (map[string]any, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	out := map[string]any{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		out[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	return out, true
}

func ParseAttributeObject(raw string) map[string]any {
	out := map[string]any{}
	if normalized, ok := normalizeAttributeObject(raw); ok {
		return normalized
	}
	loose := normalizeLooseAttributeJSON(raw)
	if loose != raw {
		if normalized, ok := normalizeAttributeObject(loose); ok {
			return normalized
		}
	}
	return out
}

func normalizeAttributeObject(raw string) (map[string]any, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	out := map[string]any{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, false
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		out[strings.ToLower(key)] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	return out, true
}

func normalizeLooseAttributeJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = singleQuotedStringsToDouble(raw)
	raw = quoteUnquotedObjectKeys(raw)
	return raw
}

func singleQuotedStringsToDouble(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	inSingle := false
	inDouble := false
	escaped := false
	for _, r := range raw {
		if escaped {
			if inSingle && r == '\'' {
				b.WriteRune('\'')
				escaped = false
				continue
			}
			if inSingle && r == '"' {
				b.WriteRune('\\')
			}
			b.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			if inSingle || inDouble {
				b.WriteRune(r)
				escaped = true
				continue
			}
			b.WriteRune(r)
			continue
		}
		if inDouble {
			if r == '"' {
				inDouble = false
			}
			b.WriteRune(r)
			continue
		}
		if inSingle {
			switch r {
			case '\'':
				b.WriteRune('"')
				inSingle = false
			case '"':
				b.WriteString(`\"`)
			default:
				b.WriteRune(r)
			}
			continue
		}
		switch r {
		case '"', '“', '”':
			b.WriteRune('"')
			inDouble = true
		case '\'', '‘', '’':
			b.WriteRune('"')
			inSingle = true
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func quoteUnquotedObjectKeys(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inString := false
	escaped := false
	afterBraceOrComma := false

	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inString {
			b.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			afterBraceOrComma = false
			b.WriteByte(ch)
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			b.WriteByte(ch)
			continue
		}
		if ch == '{' || ch == ',' {
			afterBraceOrComma = true
			b.WriteByte(ch)
			continue
		}
		if afterBraceOrComma && isLooseJSONIdentStart(ch) {
			j := i + 1
			for j < len(src) && isLooseJSONIdentPart(src[j]) {
				j++
			}
			k := j
			for k < len(src) && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n' || src[k] == '\r') {
				k++
			}
			if k < len(src) && src[k] == ':' {
				b.WriteByte('"')
				b.WriteString(src[i:j])
				b.WriteByte('"')
				i = j - 1
				afterBraceOrComma = false
				continue
			}
		}
		afterBraceOrComma = false
		b.WriteByte(ch)
	}
	return b.String()
}

func isLooseJSONIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isLooseJSONIdentPart(ch byte) bool {
	return isLooseJSONIdentStart(ch) || (ch >= '0' && ch <= '9') || ch == '-'
}

func (u CustomURL) String() string {
	if len(u.Attribute) == 0 {
		return u.URL
	}
	raw, err := json.Marshal(u.Attribute)
	if err != nil {
		return u.URL
	}
	return u.URL + "," + string(raw)
}

// SplitCustomURLList splits a newline-delimited list of URLs while keeping
// multi-line Legado custom URL JSON options (`url,{\n ... \n}`) intact (S6-08).
func SplitCustomURLList(raw string) []string {
	if !strings.Contains(raw, "{") {
		return strings.Split(raw, "\n")
	}
	var out []string
	var cur strings.Builder
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	sawMultiLineCustom := false

	flush := func() {
		item := strings.TrimSuffix(cur.String(), "\r")
		cur.Reset()
		if parsed, ok := ParseSingleCustom(item); ok {
			out = append(out, parsed.String())
			return
		}
		out = append(out, item)
	}

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if depth > 0 {
			cur.WriteByte(ch)
			if ch == '\n' {
				sawMultiLineCustom = true
			}
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && (inSingle || inDouble) {
				escaped = true
				continue
			}
			if ch == '\'' && !inDouble {
				inSingle = !inSingle
				continue
			}
			if ch == '"' && !inSingle {
				inDouble = !inDouble
				continue
			}
			if !inSingle && !inDouble {
				if ch == '{' {
					depth++
				} else if ch == '}' {
					depth--
				}
			}
			continue
		}
		if ch == ',' {
			cur.WriteByte(ch)
			// Only enter multi-line JSON tracking when ',' is immediately followed by '{' (optional spaces/tabs).
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			if j < len(raw) && raw[j] == '{' {
				cur.WriteString(raw[i+1 : j+1])
				i = j
				depth = 1
				inSingle = false
				inDouble = false
				escaped = false
			}
			continue
		}
		if ch == '\n' {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	if depth != 0 {
		// Unbalanced '{': fall back to plain line splitting with per-line normalization.
		lines := strings.Split(raw, "\n")
		for i, line := range lines {
			if parsed, ok := ParseSingleCustom(line); ok {
				lines[i] = parsed.String()
			}
		}
		return lines
	}
	if cur.Len() > 0 || !sawMultiLineCustom {
		flush()
	}
	if sawMultiLineCustom {
		filtered := out[:0]
		for _, item := range out {
			if strings.TrimSpace(item) != "" {
				filtered = append(filtered, item)
			}
		}
		return filtered
	}
	return out
}

func Absolute(baseURL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.IndexByte(raw, ',') < 0 {
		return absolutePlain(baseURL, raw)
	}
	parsed, ok := ParseSingleCustom(raw)
	if !ok {
		return absolutePlain(baseURL, raw)
	}
	parsed.URL = absolutePlain(baseURL, parsed.URL)
	return parsed.String()
}

func trimControlSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

func absolutePlain(baseURL, raw string) string {
	raw = trimControlSpace(raw)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
		return raw
	}
	if strings.HasPrefix(lower, "javascript") {
		return ""
	}
	baseURL = strings.SplitN(baseURL, ",", 2)[0]
	if i := strings.Index(baseURL, "##"); i >= 0 {
		baseURL = baseURL[:i]
	}
	if i := strings.IndexAny(baseURL, "#＃"); i >= 0 {
		baseURL = baseURL[:i]
	}
	baseURL = trimControlSpace(baseURL)
	if baseURL == "" {
		return raw
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return raw
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return base.ResolveReference(ref).String()
}

func splitAttribute(raw string) (string, string, bool) {
	for i := 0; i < len(raw); i++ {
		if raw[i] != ',' {
			continue
		}
		rest := strings.TrimSpace(raw[i+1:])
		if strings.HasPrefix(rest, "{") {
			return strings.TrimSpace(raw[:i]), rest, true
		}
	}
	return raw, "", false
}

func firstJSONObject(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "{") {
		return "", false
	}
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	for i, r := range raw {
		switch {
		case escaped:
			escaped = false
			continue
		case r == '\\':
			escaped = true
			continue
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			continue
		case r == '"' && !inSingle:
			inDouble = !inDouble
			continue
		case inSingle || inDouble:
			continue
		case r == '{':
			depth++
		case r == '}':
			depth--
			if depth == 0 {
				return raw[:i+1], true
			}
		}
	}
	return "", false
}

// StripClientOptions removes a Legado UrlOption suffix (`,{...}`) from a
// client-supplied URL, returning only the plain URL. Client回传的
// bookUrl/tocUrl/chapterUrl/exploreUrl/coverUrl must never carry js/bodyJs/
// method/headers/body/proxy/dnsip options into the source runtime: those
// options are only legitimate when generated by the source's own rules
// server-side. Stripping (rather than rejecting) keeps the plain URL usable.
func StripClientOptions(raw string) string {
	return ParseCustom(raw).URL
}

// HasClientOptions reports whether raw carries a UrlOption suffix.
func HasClientOptions(raw string) bool {
	_, _, ok := splitAttribute(trimControlSpace(raw))
	return ok
}
