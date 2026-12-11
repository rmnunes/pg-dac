package sqlgen

import (
	"github.com/rmnunes/pg-dac/internal/diff"
	"github.com/rmnunes/pg-dac/internal/model"
	"github.com/rmnunes/pg-dac/internal/safety"
)

// renderDetachPartition takes a partition out of its partitioned table
// (op.Table carries the parent it leaves). Its rows stay in it.
func renderDetachPartition(op diff.Op) []Statement {
	t := op.Table
	parent := model.QualifiedName(t.PartitionOf.Schema, t.PartitionOf.Table)
	return haz("ALTER TABLE "+parent+" DETACH PARTITION "+t.QualifiedName()+";", "",
		safety.New(safety.AccessExclusiveLock, "DETACH PARTITION locks "+parent+" ACCESS EXCLUSIVE while it runs; "+
			"from then on "+parent+" no longer returns the rows of "+t.QualifiedName()+", which stay in it"))
}

// renderAttachPartition makes an existing table a partition (op.Table carries
// the parent and bound). PostgreSQL checks every row against the bound, and
// the parent's default partition, if it has one, for rows the bound now
// claims; the parent's keys, indexes, foreign keys and row triggers are
// created on the partition or matched with what it has.
func renderAttachPartition(op diff.Op) []Statement {
	t := op.Table
	parent := model.QualifiedName(t.PartitionOf.Schema, t.PartitionOf.Table)
	return haz("ALTER TABLE "+parent+" ATTACH PARTITION "+t.QualifiedName()+" "+t.PartitionOf.Bound+";", "",
		safety.New(safety.AccessExclusiveLock, "ATTACH PARTITION locks "+t.QualifiedName()+" ACCESS EXCLUSIVE (and "+parent+
			" SHARE UPDATE EXCLUSIVE) while it reads every row to check it falls within "+t.PartitionOf.Bound+
			", and reads the default partition of "+parent+", if it has one, for rows that do; a row outside the bound makes it fail"))
}
