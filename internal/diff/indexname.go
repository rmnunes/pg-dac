package diff

import (
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/rmnunes/pg-dac/internal/model"
)

// tempIndexSuffix marks the name an index is rebuilt under (see
// OpReplaceIndex). The suffix is reserved: an index the target has under such
// a name and the source does not declare is a leftover of an interrupted
// rebuild, which the differ removes (see diffIndexes and Op.Cleanup).
const tempIndexSuffix = "_pgdac_new"

// isRebuildLeftover reports whether an index name is one a rebuild runs under.
func isRebuildLeftover(name string) bool { return strings.HasSuffix(name, tempIndexSuffix) }

// tempIndexName derives the name an index is rebuilt under before it takes the
// original name back. It is deterministic (the same plan renders the same
// script every time), fits PostgreSQL's identifier limit, and is distinct from
// every name in taken. A name too long for the suffix is truncated and stamped
// with a hash of the full name, so two long names sharing a prefix cannot
// collide after truncation.
func tempIndexName(name string, taken map[string]bool) string {
	base := name
	if len(base)+len(tempIndexSuffix) > model.MaxIdentLen {
		h := fnv.New32a()
		h.Write([]byte(name))
		tag := fmt.Sprintf("_%08x", h.Sum32())
		base = model.TruncateIdent(name, model.MaxIdentLen-len(tempIndexSuffix)-len(tag)) + tag
	}
	cand := base + tempIndexSuffix
	for n := 2; taken[cand]; n++ {
		extra := fmt.Sprintf("_%d", n)
		cand = model.TruncateIdent(base, model.MaxIdentLen-len(tempIndexSuffix)-len(extra)) + extra + tempIndexSuffix
	}
	return cand
}

// indexNamesTaken collects the names a temporary index must avoid: every
// index on either side of the comparison (leftovers of interrupted rebuilds
// excepted — a rebuild takes such a name back) and the relation's constraints
// (whose backing indexes share the namespace).
func indexNamesTaken(table *model.Table, fromIdx, toIdx []*model.Index) map[string]bool {
	taken := map[string]bool{}
	for _, i := range fromIdx {
		taken[i.Name] = true
	}
	for _, i := range toIdx {
		taken[i.Name] = true
	}
	if table != nil {
		for _, c := range table.Constraints {
			taken[c.Name] = true
		}
	}
	return taken
}
