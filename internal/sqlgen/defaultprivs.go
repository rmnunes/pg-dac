package sqlgen

import (
	"strings"

	"github.com/rmnunes/pg-dac/internal/diff"
	"github.com/rmnunes/pg-dac/internal/model"
)

// defaultPrivHead renders "ALTER DEFAULT PRIVILEGES FOR ROLE r [IN SCHEMA s]".
func defaultPrivHead(dp *model.DefaultPrivilege) string {
	head := "ALTER DEFAULT PRIVILEGES FOR ROLE " + model.QuoteIdent(dp.Role)
	if dp.Schema != "" {
		head += " IN SCHEMA " + model.QuoteIdent(dp.Schema)
	}
	return head
}

// renderGrantDefault grants a default privilege, like renderGrant: plain
// privileges in one statement, grantable ones WITH GRANT OPTION in another.
// It needs the deploying role to be a member of the entry's role (or a
// superuser); PostgreSQL refuses otherwise.
func renderGrantDefault(op diff.Op) []Statement {
	dp := op.DefaultPriv
	plain, grantable := splitGrantable(op.Grant.Privileges)
	var stmts []Statement
	add := func(privs []model.Privilege, suffix string) {
		if len(privs) == 0 {
			return
		}
		s := Statement{
			SQL: defaultPrivHead(dp) + " GRANT " + privilegeList(privs, "") + " ON " + strings.ToUpper(dp.ObjectType) +
				" TO " + granteeName(op.Grant.Grantee) + suffix + ";",
			Transactional: true,
		}
		if op.MissingForRole {
			s.Hazards = append(s.Hazards, missingRole(dp.Role))
		}
		if op.MissingRole {
			s.Hazards = append(s.Hazards, missingRole(op.Grant.Grantee))
		}
		stmts = append(stmts, s)
	}
	add(plain, "")
	add(grantable, " WITH GRANT OPTION")
	return stmts
}

// renderRevokeDefault revokes a default privilege; a privilege marked
// Grantable loses only its grant option.
func renderRevokeDefault(op diff.Op) []Statement {
	dp := op.DefaultPriv
	full, option := splitGrantable(op.Grant.Privileges)
	target := " ON " + strings.ToUpper(dp.ObjectType) + " FROM " + granteeName(op.Grant.Grantee) + ";"
	var stmts []Statement
	if len(option) > 0 {
		stmts = append(stmts, Statement{SQL: defaultPrivHead(dp) + " REVOKE GRANT OPTION FOR " + privilegeList(option, "") + target, Transactional: true})
	}
	if len(full) > 0 {
		stmts = append(stmts, Statement{SQL: defaultPrivHead(dp) + " REVOKE " + privilegeList(full, "") + target, Transactional: true})
	}
	return stmts
}
