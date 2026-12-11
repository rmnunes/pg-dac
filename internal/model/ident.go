package model

import (
	"strings"
	"unicode/utf8"
)

// QuoteIdent quotes a PostgreSQL identifier with double quotes, doubling any
// embedded double quotes. pg-dac always emits quoted identifiers in generated
// SQL: it is unconditionally safe (a quoted identifier is case-sensitive and
// matches the exact stored name) and avoids every reserved-keyword and
// folding pitfall. Introspected names are stored verbatim (the catalog's true
// name), so quoting them round-trips exactly.
func QuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// QuoteLiteral quotes a string as a PostgreSQL single-quoted literal, doubling
// embedded single quotes. Used for COMMENT bodies and similar.
func QuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// MaxIdentLen is PostgreSQL's identifier limit (NAMEDATALEN - 1), in bytes.
const MaxIdentLen = 63

// TruncateIdent cuts s to at most n bytes without splitting a multibyte
// character, as PostgreSQL does when it truncates an identifier.
func TruncateIdent(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// ObjectName builds the name PostgreSQL chooses for an implicit object, such
// as name1_name2_label for an identity or serial sequence: when the result
// would exceed the identifier limit, the longer of name1 and name2 is
// shortened first (makeObjectName in PostgreSQL's indexcmds.c).
func ObjectName(name1, name2, label string) string {
	overhead := 0
	if name2 != "" {
		overhead++
	}
	if label != "" {
		overhead += len(label) + 1
	}
	avail := MaxIdentLen - overhead
	n1, n2 := len(name1), len(name2)
	for n1+n2 > avail {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	name := TruncateIdent(name1, n1)
	if name2 != "" {
		name += "_" + TruncateIdent(name2, n2)
	}
	if label != "" {
		name += "_" + label
	}
	return name
}
