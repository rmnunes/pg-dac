package pgbac

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/rmnunes/pg-dac/internal/model"
	"github.com/rmnunes/pg-dac/internal/sqlgen"
)

// Ownership on import works like pg_restore's default: objects are created by
// the importing role and then given to the role that owned them in the
// exported database (ALTER … OWNER TO). ImportOptions.NoOwner keeps them under
// the importing role instead (pg_restore --no-owner).

// archivedOwners lists the objects whose owner the import restores, schemas
// first. Sequences owned by a column follow their table and are left out. The
// public schema, which every database comes with, keeps the owner the target
// gave it when the archive has it under pg_database_owner (PostgreSQL 15's
// default) or under a superuser (the default before 15).
func archivedOwners(archive *model.Database, superusers map[string]bool) []model.OwnedObject {
	var out []model.OwnedObject
	for _, o := range archive.OwnedObjects() {
		if o.Linked || o.Owner == "" {
			continue
		}
		if o.Ref.Kind == model.KindSchema && o.Ref.Name == "public" && (o.Owner == "pg_database_owner" || superusers[o.Owner]) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// superuserRoles names the target cluster's superusers.
func superuserRoles(ctx context.Context, conn *pgx.Conn) (map[string]bool, error) {
	rows, err := conn.Query(ctx, "SELECT rolname FROM pg_catalog.pg_roles WHERE rolsuper")
	if err != nil {
		return nil, fmt.Errorf("read superusers: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read superusers: %w", err)
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

// ownerProblems checks, before anything is created, that every archived owner
// exists in the target, that the importing role may give objects to it, and
// that it will hold CREATE on each schema it owns objects in (ALTER … OWNER TO
// requires both of the latter). target is the target as read before the
// import; the archive's schema owners and grants are what the import puts in
// place. Each problem names the statement that fixes it.
func ownerProblems(ctx context.Context, conn *pgx.Conn, archive, target *model.Database, objs []model.OwnedObject) ([]string, error) {
	roles := map[string]bool{}
	for _, o := range objs {
		roles[o.Owner] = true
	}
	if len(roles) == 0 {
		return nil, nil
	}
	exists := map[string]bool{}
	for _, r := range target.Roles {
		exists[r] = true
	}
	var missing []string
	for r := range roles {
		if !exists[r] {
			missing = append(missing, r)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return []string{fmt.Sprintf("the archive's objects are owned by role(s) %s that do not exist in the target; create them before importing, or import with --no-owner to keep every object under the importing role",
			quoteList(missing))}, nil
	}

	var me string
	if err := conn.QueryRow(ctx, "SELECT current_user").Scan(&me); err != nil {
		return nil, fmt.Errorf("read the importing role: %w", err)
	}
	// PostgreSQL 16 split SET ROLE out of membership (GRANT … WITH SET); ALTER
	// … OWNER TO checks the same right as SET ROLE.
	mode := "MEMBER"
	if target.MajorVersion() >= 16 {
		mode = "SET"
	}
	var problems []string
	for _, r := range sortedKeys(roles) {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT pg_catalog.pg_has_role(current_user, $1::text::name, $2)", r, mode).Scan(&ok); err != nil {
			return nil, fmt.Errorf("check whether %s can act as %s: %w", me, r, err)
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("the importing role %s must be able to act as %s to give it the objects it owns: GRANT %s TO %s",
				model.QuoteIdent(me), model.QuoteIdent(r), model.QuoteIdent(r), model.QuoteIdent(me)))
		}
	}

	// CREATE on each schema a role will own objects in: held as the schema's
	// owner, through a grant to it, PUBLIC or a role it inherits from, or as a
	// superuser.
	type pair struct{ role, schema string }
	need := map[pair]bool{}
	for _, o := range objs {
		if o.Ref.Kind != model.KindSchema && o.Ref.Schema != "" {
			need[pair{o.Owner, o.Ref.Schema}] = true
		}
	}
	schemaOwner := map[string]string{}
	for _, s := range target.Schemas {
		schemaOwner[s.Name] = s.Owner
	}
	for _, o := range objs {
		if o.Ref.Kind == model.KindSchema {
			schemaOwner[o.Ref.Name] = o.Owner
		}
	}
	creators := map[string][]string{} // schema -> roles granted CREATE ("" = PUBLIC)
	for _, s := range archive.Schemas {
		for _, g := range s.Grants {
			for _, p := range g.Privileges {
				if p.Type == "CREATE" {
					creators[s.Name] = append(creators[s.Name], g.Grantee)
				}
			}
		}
	}
	pairs := make([]pair, 0, len(need))
	for p := range need {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].schema != pairs[j].schema {
			return pairs[i].schema < pairs[j].schema
		}
		return pairs[i].role < pairs[j].role
	})
	for _, p := range pairs {
		holders := append([]string{schemaOwner[p.schema]}, creators[p.schema]...)
		ok := false
		for _, h := range holders {
			if h == "" || h == p.role {
				ok = true // PUBLIC, or the role itself
				break
			}
		}
		if !ok {
			if err := conn.QueryRow(ctx, `SELECT r.rolsuper OR EXISTS (
  SELECT 1 FROM pg_catalog.pg_roles h WHERE h.rolname = ANY($2) AND pg_catalog.pg_has_role(r.oid, h.oid, 'USAGE'))
FROM pg_catalog.pg_roles r WHERE r.rolname = $1`, p.role, holders).Scan(&ok); err != nil {
				return nil, fmt.Errorf("check CREATE on schema %s for %s: %w", p.schema, p.role, err)
			}
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("%s owns objects in schema %s but will not hold CREATE on it, which taking them over requires: grant it in the exported database (GRANT CREATE ON SCHEMA %s TO %s) and export again, or import with --no-owner",
				model.QuoteIdent(p.role), model.QuoteIdent(p.schema), model.QuoteIdent(p.schema), model.QuoteIdent(p.role)))
		}
	}
	return problems, nil
}

// ownerStatements gives each archived object back to its owner where the
// imported database (read after the import) has it under another role.
func ownerStatements(objs []model.OwnedObject, imported *model.Database) []string {
	current := imported.Owners()
	var out []string
	for _, o := range objs {
		if cur, ok := current[o.Ref.Key()]; ok && cur != o.Owner {
			out = append(out, sqlgen.AlterOwnerSQL(o.Ref, o.Function, o.Owner))
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func ownerSummary(n int) string {
	if n == 1 {
		return "giving 1 object back to its owner"
	}
	return fmt.Sprintf("giving %d objects back to their owners", n)
}
