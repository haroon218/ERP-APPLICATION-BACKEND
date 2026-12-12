package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The migration role (docs/04 §roles, ADR-0001):
//
//	erp_owner  NOLOGIN, CREATEROLE (0001 creates erp_app), BYPASSRLS (migrations that copy rows and
//	           the SECURITY DEFINER helpers in 0010, 0012 and 0060 must see every tenant). Owns all objects.
//	erp_app    the API and workers; owns nothing, so forced RLS applies.
//
// In development and tests the owner URL logs in as the superuser "postgres", which creates the
// role here. In production a DBA creates it once and grants it to the migration login:
//
//	CREATE ROLE erp_owner NOLOGIN CREATEROLE BYPASSRLS;
//	GRANT CREATE ON DATABASE erp TO erp_owner;
//	GRANT USAGE, CREATE ON SCHEMA public TO erp_owner;
//	GRANT erp_owner TO erp_migrator;

// prepareOwnerRole makes sure role exists and may run the migrations, then hands every object in the
// application schemas (and goose's version table) that another role owns over to it. The hand-over
// is a no-op once done, so it is cheap on every start.
//
// It reports false when the migrations should run as the login itself: the login is not a superuser,
// the role does not exist, and the login can do the role's job (CREATEROLE and BYPASSRLS), as a hosted
// database's admin login can (Neon's neondb_owner, ADR-0031).
func prepareOwnerRole(ctx context.Context, cfg *pgx.ConnConfig, role string) (bool, error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)

	var super, exists, member, capable bool
	if err := conn.QueryRow(ctx, `
		SELECT r.rolsuper, r.rolcreaterole AND r.rolbypassrls,
		       EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1),
		       CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)
		            THEN pg_has_role(current_user, $1::name, 'MEMBER') ELSE false END
		FROM pg_roles r WHERE r.rolname = current_user`, role).Scan(&super, &capable, &exists, &member); err != nil {
		return false, fmt.Errorf("db: inspect roles: %w", err)
	}
	if !super && !exists && capable {
		return false, nil
	}
	if _, err := conn.Exec(ctx, `SELECT set_config('erp.owner_role', $1, false)`, role); err != nil {
		return false, err
	}
	q := pgx.Identifier{role}.Sanitize()
	if !super {
		if !exists || !member {
			return false, fmt.Errorf("db: the migration login must be a superuser or a member of role %s; create it as a superuser: "+
				"CREATE ROLE %s NOLOGIN CREATEROLE BYPASSRLS; GRANT CREATE ON DATABASE <db> TO %s; "+
				"GRANT USAGE, CREATE ON SCHEMA public TO %s; GRANT %s TO <migration login> (or set ERP_DB_OWNER_ROLE=none)",
				role, q, q, q, q)
		}
	} else {
		stmts := []string{}
		if !exists {
			stmts = append(stmts, `CREATE ROLE `+q+` NOLOGIN NOSUPERUSER CREATEROLE BYPASSRLS`)
		} else {
			stmts = append(stmts, `ALTER ROLE `+q+` NOSUPERUSER CREATEROLE BYPASSRLS`)
		}
		stmts = append(stmts,
			`DO $$ BEGIN
			   EXECUTE format('GRANT CREATE ON DATABASE %I TO %I', current_database(), current_setting('erp.owner_role'));
			 END $$`,
			`GRANT USAGE, CREATE ON SCHEMA public TO `+q,
		)
		for _, s := range stmts {
			if _, err := conn.Exec(ctx, s); err != nil {
				return false, fmt.Errorf("db: prepare role %s: %w", role, err)
			}
		}
	}
	if _, err := conn.Exec(ctx, handOverObjects); err != nil {
		return false, fmt.Errorf("db: hand objects over to %s: %w", role, err)
	}
	return true, nil
}

// handOverObjects changes the owner of the application's objects to the role named in the
// erp.owner_role setting: schemas, tables (partitions included), views, sequences not owned by a
// column, standalone types and domains, and routines, in every non-system schema, plus goose's
// version table in public. Objects of extensions are left alone; indexes, column sequences and
// row types follow their table. Only objects the current login may manage are touched.
const handOverObjects = `
DO $$
DECLARE
  target text := current_setting('erp.owner_role');
  target_oid oid := (SELECT oid FROM pg_roles WHERE rolname = current_setting('erp.owner_role'));
  r record;
BEGIN
  FOR r IN
    SELECT n.nspname FROM pg_namespace n
    WHERE n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
      AND n.nspowner <> target_oid AND pg_has_role(current_user, n.nspowner, 'MEMBER')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_namespace'::regclass AND d.objid = n.oid AND d.deptype = 'e')
  LOOP
    EXECUTE format('ALTER SCHEMA %I OWNER TO %I', r.nspname, target);
  END LOOP;

  FOR r IN
    SELECT c.oid::regclass::text AS rel, c.relkind FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE ((n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%')
           OR (n.nspname = 'public' AND c.relname = 'goose_db_version'))
      AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S', 'c')
      AND c.relowner <> target_oid AND pg_has_role(current_user, c.relowner, 'MEMBER')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
      AND NOT (c.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_depend d
               WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')))
  LOOP
    EXECUTE format('ALTER %s %s OWNER TO %I',
      CASE r.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'f' THEN 'FOREIGN TABLE'
                     WHEN 'S' THEN 'SEQUENCE' WHEN 'c' THEN 'TYPE' ELSE 'TABLE' END,
      r.rel, target);
  END LOOP;

  FOR r IN
    SELECT t.oid::regtype::text AS typ, t.typtype FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
    WHERE n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
      AND t.typtype IN ('e', 'd', 'r')
      AND t.typowner <> target_oid AND pg_has_role(current_user, t.typowner, 'MEMBER')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype IN ('e', 'i'))
  LOOP
    EXECUTE format('ALTER %s %s OWNER TO %I', CASE WHEN r.typtype = 'd' THEN 'DOMAIN' ELSE 'TYPE' END, r.typ, target);
  END LOOP;

  FOR r IN
    SELECT p.oid::regprocedure::text AS fn FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE n.nspname NOT IN ('public', 'information_schema') AND n.nspname NOT LIKE 'pg\_%'
      AND p.proowner <> target_oid AND pg_has_role(current_user, p.proowner, 'MEMBER')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
  LOOP
    EXECUTE format('ALTER ROUTINE %s OWNER TO %I', r.fn, target);
  END LOOP;
END $$`
