package relay

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresCreatesMissingDatabase(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL for managed integration tests")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	target, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}

	// Include characters that require PostgreSQL identifier quoting.
	name := "relay test-" + strings.ToLower(rand.Text())
	target.Path, target.RawPath = "/"+name, ""
	defer func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + pgx.Identifier{name}.Sanitize() + " WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()

	results := make(chan error, 2)
	for range cap(results) {
		go func() {
			db, err := openPostgres(t.Context(), target.String())
			if err != nil {
				results <- err
				return
			}
			defer db.Close()
			var rows int
			err = db.QueryRowContext(t.Context(), "SELECT count(*) FROM relay_state WHERE id=1 AND updated_at IS NULL").Scan(&rows)
			if err == nil && rows != 1 {
				t.Errorf("found %d initial state rows, want 1", rows)
			}
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestPostgresMigratesReleaseSchema(t *testing.T) {
	ctx := t.Context()
	dsn := databaseForTest(t)
	old, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.ExecContext(ctx, legacyPostgresSchema+`
		UPDATE relay_state SET updated_at='2026-01-02T03:04:05Z' WHERE id=1;
		INSERT INTO relay_activities VALUES('run','{"id":"run"}',now(),'run',5,28,5,1680,true);
		INSERT INTO relay_originals VALUES('file','archive.tcx.gz','Original.tcx','tcx');
		INSERT INTO relay_sources VALUES('tcx','source','run','file');
		INSERT INTO relay_passkeys VALUES(decode('abcd','hex'),'{"counter":7}');
	`); err != nil {
		t.Fatal(err)
	}

	snapshot := func(db *sql.DB) string {
		t.Helper()
		var data string
		err := db.QueryRowContext(ctx, `SELECT jsonb_build_object(
			'state', (SELECT to_jsonb(s) FROM relay_state s WHERE id=1),
			'activities', (SELECT jsonb_agg(a) FROM relay_activities a),
			'originals', (SELECT jsonb_agg(o) FROM relay_originals o),
			'sources', (SELECT jsonb_agg(s) FROM relay_sources s),
			'passkeys', (SELECT jsonb_agg(p) FROM relay_passkeys p),
			'constraints', (SELECT jsonb_agg(conname ORDER BY conname) FROM pg_constraint
				WHERE connamespace=current_schema()::regnamespace),
			'indexes', (SELECT jsonb_agg(indexname ORDER BY indexname) FROM pg_indexes
				WHERE schemaname=current_schema()))`).Scan(&data)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := snapshot(old)
	migrated, err := openPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if after := snapshot(migrated); after != before {
		t.Fatalf("migration changed v0.0.1 rows or constraints:\nbefore %s\nafter  %s", before, after)
	}
}

// Schema used by v0.0.1.
const legacyPostgresSchema = `
CREATE TABLE IF NOT EXISTS relay_state (
  id integer PRIMARY KEY CHECK (id = 1),
  updated_at timestamptz
);
INSERT INTO relay_state(id) VALUES (1) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS relay_activities (
  id text PRIMARY KEY,
  data jsonb NOT NULL,
  started timestamptz NOT NULL,
  kind text NOT NULL,
  distance double precision NOT NULL,
  minutes double precision NOT NULL,
  run_distance double precision NOT NULL,
  run_seconds double precision NOT NULL,
  deleted boolean NOT NULL DEFAULT false
);
CREATE INDEX IF NOT EXISTS relay_activity_started ON relay_activities(started);
CREATE TABLE IF NOT EXISTS relay_originals (
  id text PRIMARY KEY, object_key text NOT NULL, name text NOT NULL, type text NOT NULL
);
CREATE TABLE IF NOT EXISTS relay_sources (
  source text NOT NULL, source_id text NOT NULL,
  activity_id text NOT NULL REFERENCES relay_activities(id),
  original_id text NOT NULL REFERENCES relay_originals(id),
  PRIMARY KEY(source, source_id)
);
CREATE TABLE IF NOT EXISTS relay_passkeys (
  id bytea PRIMARY KEY, credential jsonb NOT NULL
);`

func TestPostgresProvisionedDatabaseWithRestrictedRole(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL for managed integration tests")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	target, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	name := "relay_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{name}.Sanitize()
	const password = "relay-restricted-test-password"
	if _, err := admin.ExecContext(ctx, "CREATE ROLE "+identifier+" LOGIN NOCREATEDB PASSWORD '"+password+"'"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + identifier + " WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		if _, err := admin.Exec("DROP ROLE " + identifier); err != nil {
			t.Error(err)
		}
	}()
	target.Path, target.RawPath = "/"+name, ""
	target.User = url.UserPassword(name, password)

	if db, err := openPostgres(ctx, target.String()); err == nil {
		db.Close()
		t.Fatal("role without CREATEDB created a database")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("wanted insufficient privilege, got %v", err)
		}
	}
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+identifier+" OWNER "+identifier); err != nil {
		t.Fatal(err)
	}
	db, err := openPostgres(ctx, target.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, "SELECT id FROM relay_state").Scan(new(int)); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresInvalidConnectionStringOmitsPassword(t *testing.T) {
	_, err := openPostgres(t.Context(), "postgres://role:synthetic-password@localhost:invalid/relay")
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") || strings.Contains(err.Error(), "synthetic-password") {
		t.Fatalf("expected a redacted DATABASE_URL error, got %v", err)
	}
}
