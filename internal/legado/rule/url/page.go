package urlrule

import (
	"regexp"
	"strings"
)

var pageListPattern = regexp.MustCompile(`<([^<>]+)>`)

func ReplacePagePlaceholders(input string, page int) string {
	if page < 1 {
		page = 1
	}
	if !strings.Contains(input, "<") {
		return input
	}
	return pageListPattern.ReplaceAllStringFunc(input, func(match string) string {
		inner := match[1 : len(match)-1]
		if !isPageListToken(inner) {
			return match
		}
		pages := strings.Split(inner, ",")
		index := min(page-1, len(pages)-1)
		return strings.TrimFunc(pages[index], func(r rune) bool { return r <= ' ' })
	})
}

func isPageListToken(inner string) bool {
	if !strings.Contains(inner, ",") {
		return false
	}
	trimmed := strings.TrimSpace(inner)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "!") || strings.HasPrefix(trimmed, "?") || strings.HasSuffix(trimmed, "/") {
		return false
	}
	if strings.EqualFold(trimmed, "js") || strings.EqualFold(trimmed, "/js") {
		return false
	}
	firstComma := strings.IndexByte(trimmed, ',')
	prefix := trimmed[:firstComma]
	if idx := strings.IndexAny(prefix, " \t\r\n"); idx > 0 && strings.Contains(prefix[idx:], "=") {
		return false
	}
	return true
}
