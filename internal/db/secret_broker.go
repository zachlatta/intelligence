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
// security, owning no table, and able to delete nothing and to write only the columns of
// secretBrokerWrites. The broker refuses to start otherwise, so it never runs as the server's owner.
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
				has_table_privilege(current_user, c.oid, 'DELETE, TRUNCATE, TRIGGER'),
				coalesce(array_agg(a.attname::text ORDER BY a.attnum) FILTER (WHERE has_column_privilege(current_user, c.oid, a.attnum, 'INSERT')), '{}'),
				coalesce(array_agg(a.attname::text ORDER BY a.attnum) FILTER (WHERE has_column_privilege(current_user, c.oid, a.attnum, 'UPDATE')), '{}')
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm', 'f') GROUP BY c.oid, c.relname, c.relowner ORDER BY 1`)
		if err != nil {
			return err
		}
		type rel struct {
			name           string
			owns, removes  bool
			insert, update []string
		}
		rels, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
			var v rel
			return v, r.Scan(&v.name, &v.owns, &v.removes, &v.insert, &v.update)
		})
		if err != nil {
			return err
		}
		for _, r := range rels {
			may := secretBrokerWrites[r.name]
			if r.owns {
				problems = append(problems, "it owns "+r.name)
			}
			if r.removes {
				problems = append(problems, "it can delete from "+r.name)
			}
			if c := beyond(r.insert, may.insert); c != "" {
				problems = append(problems, "it can insert "+r.name+"."+c)
			}
			if c := beyond(r.update, may.update); c != "" {
				problems = append(problems, "it can change "+r.name+"."+c)
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("secret broker database role is wrong: %s", strings.Join(problems, "; "))
	}
	return nil
}

// beyond is the first of got that may (names between spaces) does not name.
func beyond(got []string, may string) string {
	for _, c := range got {
		if !strings.Contains(" "+may+" ", " "+c+" ") {
			return c
		}
	}
	return ""
}

// secretBrokerWrites is every column the broker's role may fill or change, by table. What is not here it may not write: no
// column that says who a caller is, how long it is let in or what the owner decided. A release that lets the role write
// more needs a broker that knows it running first: the one before would not start again.
var secretBrokerWrites = map[string]struct{ insert, update string }{
	"derived_credentials": {"account_id run_credential_id kind host upstream_ref delivery minted_at expires_at bot_turn_id",
		"last_used_at revoked_at revoke_result"},
	"secret_github_tokens": {"derived_credential_id account_id repo profile installation_id permissions land_lease_id sealed minted_at expires_at", "sealed"},
	// Where what the broker mints goes next. No migration has made it yet.
	"issued_credentials": {"id account_id kind parent_id turn_id host upstream_id delivery sealed created_at expires_at state",
		"sealed last_used_at revoked_at revoke_result"},
	"secret_approvals": {"account_id catalog_id run_id scope why cost_estimate shell_id", "used_at"},
	"secret_requests":  {"account_id run_id name delivery source why access", ""},
	"secret_events":    {"id account_id at kind run_id run_credential_id derived_credential_id host container_id secret_name delivery destination use_count first_use_at last_use_at detail caller", ""},
	// Its own kinds of row only (the policy broker_records), from the release that drops secret_events on.
	"audit":                {"account_id at action result actor_kind actor_id grant_id object_kind object_id run_id turn_id host data", ""},
	"secret_broker_roots":  {"account_id name sealed created_at updated_at", "sealed updated_at"},
	"secret_broker_status": {"account_id version capabilities started_at seen_at", "account_id version capabilities started_at seen_at"},
}
