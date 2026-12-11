package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateIdentKeepsCharactersWhole(t *testing.T) {
	s := strings.Repeat("a", 62) + "é" // 'é' is two bytes, straddling byte 63
	got := TruncateIdent(s, MaxIdentLen)
	if got != strings.Repeat("a", 62) || !utf8.ValidString(got) {
		t.Fatalf("TruncateIdent = %q", got)
	}
	if got := TruncateIdent("short", MaxIdentLen); got != "short" {
		t.Fatalf("TruncateIdent(short) = %q", got)
	}
}

// ObjectName must agree with PostgreSQL's makeObjectName, which names the
// sequence of an identity column.
func TestObjectNameMatchesPostgres(t *testing.T) {
	long := strings.Repeat("t", 70)
	cases := []struct{ n1, n2, label, want string }{
		{"orders", "id", "seq", "orders_id_seq"},
		// the longer name gives way first
		{long, "id", "seq", strings.Repeat("t", 56) + "_id_seq"},
		{long, long, "seq", strings.Repeat("t", 29) + "_" + strings.Repeat("t", 29) + "_seq"},
		{strings.Repeat("é", 40), "id", "seq", strings.Repeat("é", 28) + "_id_seq"},
	}
	for _, c := range cases {
		got := ObjectName(c.n1, c.n2, c.label)
		if got != c.want {
			t.Errorf("ObjectName(%d bytes, %q, %q) = %q, want %q", len(c.n1), c.n2, c.label, got, c.want)
		}
		if len(got) > MaxIdentLen || !utf8.ValidString(got) {
			t.Errorf("ObjectName result %q is not a valid identifier", got)
		}
	}
}
