package diff

import (
	"strings"

	"github.com/rmnunes/pg-dac/internal/model"
)

// repartition handles a table both sides have whose partition membership
// differs: a table that becomes a partition is attached (ALTER TABLE parent
// ATTACH PARTITION), a partition that becomes a table is detached, and a
// partition that moves to another bound or parent is detached and attached
// again. Its rows stay where they are in every case.
//
// It returns the two tables the rest of the table diff compares: from is the
// table as it is once any DETACH has run, to the table as it has to be just
// before any ATTACH. ok is false when the change cannot be planned; an
// OpUnsupported saying why has been added and the table is skipped.
func repartition(cs *ChangeSet, toDB *model.Database, prev, cur *model.Table) (from, to *model.Table, ok bool) {
	was, will := prev.PartitionOf, cur.PartitionOf
	switch {
	case was == nil && will == nil, was != nil && will != nil && *was == *will:
		return prev, cur, true
	case was != nil && will != nil && was.Schema == will.Schema && was.Table == will.Table:
		// A new bound under the same parent. What the partition holds through
		// its parent becomes its own on DETACH and is merged with the parent's
		// again on ATTACH, so only its own objects are compared, as usual.
		cs.add(Op{Type: OpDetachPartition, Owner: prev.Ref(), Table: prev,
			Reason: "bound " + was.Bound + " → " + will.Bound})
		cs.add(Op{Type: OpAttachPartition, Owner: cur.Ref(), Table: cur,
			Reason: "bound " + was.Bound + " → " + will.Bound})
		return prev, cur, true
	}

	from = prev
	if was != nil {
		if prev.Inherited == nil {
			cs.add(Op{Type: OpUnsupported, Owner: cur.Ref(), Table: cur,
				Reason: "table " + cur.QualifiedName() + ": detaching a partition is planned from the target's catalog (what it holds through its parent), " +
					"which this comparison does not have; compare against the live database"})
			return nil, nil, false
		}
		cs.add(Op{Type: OpDetachPartition, Owner: prev.Ref(), Table: prev})
		from = detached(prev)
	}
	to = cur
	if will != nil {
		parent := toDB.Table(will.Schema, will.Table)
		if parent == nil {
			cs.add(Op{Type: OpUnsupported, Owner: cur.Ref(), Table: cur,
				Reason: "table " + cur.QualifiedName() + ": the partitioned table " + model.QualifiedName(will.Schema, will.Table) + " it is a partition of is not in the desired state"})
			return nil, nil, false
		}
		to = attachable(from, cur, parent)
		cs.add(Op{Type: OpAttachPartition, Owner: cur.Ref(), Table: cur})
	}
	return from, to, true
}

// detached is a partition as DETACH PARTITION leaves it: a table whose
// columns, and the constraints and indexes it held through its parent, are
// its own under the names they had; triggers cloned from the parent are gone.
// Every slice is fresh: Inherited may be shared with a stored model the daemon
// re-plans from, and later stages append to a table's columns.
func detached(p *model.Table) *model.Table {
	t := *p
	t.PartitionOf = nil
	t.Inherited = nil
	t.Columns = append([]*model.Column{}, p.Inherited.Columns...)
	t.Constraints = append(append([]*model.Constraint{}, p.Constraints...), p.Inherited.Constraints...)
	t.Indexes = append(append([]*model.Index{}, p.Indexes...), p.Inherited.Indexes...)
	return &t
}

// attachable is the table base has to become before ATTACH PARTITION can
// make it the partition cur of parent. PostgreSQL requires exactly the
// parent's columns, with their types and NOT NULL, and every CHECK constraint
// of the parent under the same name. The parent's keys, foreign keys and
// indexes are created on the partition by the attach when it has no
// equivalent, and merged with an equivalent it has: those are kept, the rest
// of what base has and cur does not is removed first. Column comments and
// storage settings, which a partition can carry but the model does not, are
// left as base has them.
func attachable(base, cur, parent *model.Table) *model.Table {
	t := *cur
	baseCols := indexColumns(base)
	t.Columns = nil
	for _, pc := range parent.Columns {
		c := *pc
		c.Comment, c.Storage, c.Compression, c.StatsTarget = "", "", "", nil
		if bc, ok := baseCols[pc.Name]; ok {
			c.Comment, c.Storage, c.Compression, c.StatsTarget = bc.Comment, bc.Storage, bc.Compression, bc.StatsTarget
		}
		t.Columns = append(t.Columns, &c)
	}

	t.Constraints = append([]*model.Constraint{}, cur.Constraints...)
	own := map[string]bool{}
	for _, c := range cur.Constraints {
		own[c.Name] = true
	}
	for _, pc := range parent.Constraints {
		if own[pc.Name] {
			continue
		}
		if pc.Type == model.ConstraintCheck {
			c := *pc
			c.Comment = ""
			if bc := constraintNamed(base, pc.Name); bc != nil && bc.Definition == pc.Definition {
				c.Comment = bc.Comment
			}
			t.Constraints = append(t.Constraints, &c)
			own[c.Name] = true
			continue
		}
		for _, bc := range base.Constraints {
			if !own[bc.Name] && bc.Type == pc.Type && bc.Definition == pc.Definition {
				t.Constraints = append(t.Constraints, bc)
				own[bc.Name] = true
				break
			}
		}
	}

	t.Indexes = append([]*model.Index{}, cur.Indexes...)
	ownIdx := map[string]bool{}
	for _, i := range cur.Indexes {
		ownIdx[i.Name] = true
	}
	for _, pi := range parent.Indexes {
		for _, bi := range base.Indexes {
			if !ownIdx[bi.Name] && sameIndexBody(bi, pi) {
				t.Indexes = append(t.Indexes, bi)
				ownIdx[bi.Name] = true
				break
			}
		}
	}
	return &t
}

// sameIndexBody reports whether two indexes are built alike, whatever they
// and their tables are called — what ATTACH PARTITION matches a partition's
// index against its parent's by.
func sameIndexBody(a, b *model.Index) bool {
	return a.IsUnique == b.IsUnique && indexBody(a.Definition) == indexBody(b.Definition)
}

func indexBody(def string) string {
	if i := strings.Index(def, " USING "); i >= 0 {
		return def[i:]
	}
	return def
}

func constraintNamed(t *model.Table, name string) *model.Constraint {
	for _, c := range t.Constraints {
		if c.Name == name {
			return c
		}
	}
	return nil
}
