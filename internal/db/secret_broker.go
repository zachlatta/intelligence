package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SecretBrokerGroup is the role the secret broker's login role belongs to. The migration that
// makes the secret_* tables grants it exactly what the broker may do: read the catalog, grants,
// run credentials and a few run and session columns; write only derived_credentials (never a
// gateway token), audit (only secret.* rows) and secret_* tables, never a grant or an approval's decision.
const SecretBrokerGroup = "intelligence_secret_broker"

// EnsureSecretBrokerRole creates or updates the login role `intelligence secret-broker` connects
// as: a member of SecretBrokerGroup, with no other power. It refuses a role that exists and is not
// already the broker's, so it never turns another role into one. The pool must connect as a role
// that can create roles (the server's owner).
func EnsureSecretBrokerRole(ctx context.Context, p *pgxpool.Pool, role, password string) error {
	if role == "" || password == "" {
		return errors.New("secret broker role needs a name and a password")
	}
	if role == SecretBrokerGroup {
		return fmt.Errorf("secret broker login role must not be %s itself, which holds the grants", SecretBrokerGroup)
	}
	var exists, member bool
	if err := p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1),
		EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member JOIN pg_roles g ON g.oid = m.roleid
			WHERE r.rolname = $1 AND g.rolname = $2)`, role, SecretBrokerGroup).Scan(&exists, &member); err != nil {
		return err
	}
	if exists && !member {
		return fmt.Errorf("role %s exists and is not the secret broker's: choose another name", role)
	}
	verb := "ALTER"
	if !exists {
		verb = "CREATE"
	}
	var setPassword string
	if err := p.QueryRow(ctx, "SELECT format('"+verb+" ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT NOBYPASSRLS NOREPLICATION PASSWORD %L', $1::text, $2::text)",
		role, password).Scan(&setPassword); err != nil {
		return err
	}
	var dbName string
	if err := p.QueryRow(ctx, "SELECT current_database()").Scan(&dbName); err != nil {
		return err
	}
	r := pgx.Identifier{role}.Sanitize()
	for _, s := range []string{
		setPassword,
		"GRANT " + pgx.Identifier{SecretBrokerGroup}.Sanitize() + " TO " + r,
		"ALTER ROLE " + r + " SET statement_timeout = '30s'",
		"GRANT CONNECT ON DATABASE " + pgx.Identifier{dbName}.Sanitize() + " TO " + r,
	} {
		if _, err := p.Exec(ctx, s); err != nil {
			return fmt.Errorf("secret broker role: %w", err)
		}
	}
	return nil
}

// CheckSecretBrokerRole verifies the pool connects as the broker's role and no more: a member of
// SecretBrokerGroup, not a superuser, not able to create roles or databases or to bypass row-level
// security, owning no table, and able to write only derived_credentials, audit and secret_* tables. The
// broker refuses to start otherwise, so it never runs as the server's owner.
func CheckSecretBrokerRole(ctx context.Context, p *pgxpool.Pool) error {
	var super, createRole, createDB, bypass, member bool
	if err := p.QueryRow(ctx, `SELECT rolsuper, rolcreaterole, rolcreatedb, rolbypassrls,
			pg_has_role(current_user, $1, 'USAGE')
		FROM pg_roles WHERE rolname = current_user`, SecretBrokerGroup).Scan(&super, &createRole, &createDB, &bypass, &member); err != nil {
		return err
	}
	var problems []string
	if super {
		problems = append(problems, "it is a superuser")
	}
	if createRole || createDB {
		problems = append(problems, "it can create roles or databases")
	}
	if bypass {
		problems = append(problems, "it bypasses row-level security")
	}
	if !member {
		problems = append(problems, "it is not a member of "+SecretBrokerGroup)
	}
	if !super {
		rows, err := p.Query(ctx, `SELECT c.relname, pg_get_userbyid(c.relowner) = current_user,
				has_table_privilege(current_user, c.oid, 'INSERT, UPDATE, DELETE, TRUNCATE')
				OR has_any_column_privilege(current_user, c.oid, 'INSERT, UPDATE')
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm', 'f') ORDER BY 1`)
		if err != nil {
			return err
		}
		type rel struct {
			name         string
			owns, writes bool
		}
		rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
			var v rel
			return v, r.Scan(&v.name, &v.owns, &v.writes)
		})
		if err != nil {
			return err
		}
		for _, r := range rels {
			switch {
			case r.owns:
				problems = append(problems, "it owns "+r.name)
			case r.writes && !SecretBrokerWrites(r.name):
				problems = append(problems, "it can write "+r.name)
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("secret broker database role is wrong: %s", strings.Join(problems, "; "))
	}
	return nil
}

// SecretBrokerWrites is whether the broker's role may write table: derived_credentials, audit and the
// secret_* tables, and nothing else.
func SecretBrokerWrites(table string) bool {
	return table == "derived_credentials" || table == "audit" || strings.HasPrefix(table, "secret_")
}
