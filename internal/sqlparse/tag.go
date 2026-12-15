package sqlparse

import (
	"net/url"
	"strings"
)

// Tag names the request that a statement belongs to.
type Tag struct {
	Route   string
	Request string
}

// ParseTag reads a sqlcommenter-style comment at the end or the start of sql,
// such as /*route='%2Fcoupons',req='a81f'*/, and returns sql without it.
func ParseTag(sql string) (Tag, string) {
	trimmed := strings.TrimRight(sql, "; \t\r\n")
	if i := strings.LastIndex(trimmed, "/*"); i >= 0 && strings.HasSuffix(trimmed[i+2:], "*/") {
		if tag, ok := parsePairs(trimmed[i+2 : len(trimmed)-2]); ok {
			return tag, strings.TrimSpace(trimmed[:i])
		}
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(sql), "/*"); ok {
		if comment, rest, ok := strings.Cut(rest, "*/"); ok {
			if tag, ok := parsePairs(comment); ok {
				return tag, strings.TrimSpace(rest)
			}
		}
	}
	return Tag{}, sql
}

func parsePairs(comment string) (Tag, bool) {
	var tag Tag
	for rest := comment; ; {
		key, after, ok := strings.Cut(rest, "='")
		if !ok {
			break
		}
		value, next, ok := cutQuoted(after)
		if !ok {
			return Tag{}, false
		}
		switch strings.Trim(key, ", \t\r\n") {
		case "route":
			tag.Route = value
		case "req":
			tag.Request = value
		}
		rest = next
	}
	return tag, tag != Tag{}
}

// cutQuoted splits at the closing quote, which is the first one that is not
// escaped with a backslash, and decodes the value before it.
func cutQuoted(s string) (value, rest string, ok bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'':
			raw := strings.ReplaceAll(s[:i], `\'`, `'`)
			if decoded, err := url.PathUnescape(raw); err == nil {
				raw = decoded
			}
			return raw, s[i+1:], true
		}
	}
	return "", "", false
}
