package relay

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestPostgresConcurrentMigration(t *testing.T) {
	dsn := databaseForTest(t)
	results := make(chan error, 2)
	for range cap(results) {
		go func() {
			db, closeDB, err := openPostgres(t.Context(), dsn)
			if err != nil {
				results <- err
				return
			}
			defer closeDB()
			var states []relayStateRow
			err = db.WithContext(t.Context()).Find(&states).Error
			if err == nil && (len(states) != 1 || states[0].ID != relayStateID || states[0].UpdatedAt != nil) {
				t.Errorf("unexpected initial relay state: %+v", states)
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

type oldActivityIndex struct {
	Started time.Time `gorm:"index:relay_activity_started"`
}

func (oldActivityIndex) TableName() string { return "relay_activities" }

func TestPostgresMigratesPopulatedTablesAndIndexes(t *testing.T) {
	ctx := t.Context()
	dsn := databaseForTest(t)
	old, closeOld, err := openPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOld()
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := old.Model(&relayStateRow{ID: relayStateID}).Update("updated_at", stamp).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&relayActivityRow{ID: "run", Data: []byte(`{"id":"run"}`), Started: stamp, Kind: "run", Distance: 5, Minutes: 28, MeasuredDistanceKM: 5, MeasuredDurationSeconds: 1680, Deleted: true},
		&relayOriginalRow{ID: "file", Key: "archive.tcx.gz", Name: "Original.tcx", Type: "tcx"},
		&relaySourceRow{Source: "tcx", SourceID: "source", ActivityID: "run", OriginalID: "file"},
		&relayPasskeyRow{ID: []byte{0xab, 0xcd}, Credential: []byte(`{"counter":7}`)},
	} {
		if err := old.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	activityIndexes := map[string]string{
		"relay_activity_timeline":             "(started DESC, id)",
		"relay_activity_unique_start":         "(started)",
		"relay_activity_status_timeline":      "(deleted, started DESC, id)",
		"relay_activity_kind_status_timeline": "(kind, deleted, started DESC, id)",
	}
	migrator := old.Migrator()
	if err := migrator.DropColumn(&relayActivityRow{}, "kind_override"); err != nil {
		t.Fatal(err)
	}
	for name := range activityIndexes {
		if err := migrator.DropIndex(&relayActivityRow{}, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrator.DropIndex(&relaySourceRow{}, "relay_source_activity"); err != nil {
		t.Fatal(err)
	}
	if err := migrator.CreateIndex(&oldActivityIndex{}, "relay_activity_started"); err != nil {
		t.Fatal(err)
	}

	snapshot := func(db *gorm.DB) string {
		t.Helper()
		var state []relayStateRow
		var activities []relayActivityRow
		var originals []relayOriginalRow
		var sources []relaySourceRow
		var passkeys []relayPasskeyRow
		for _, rows := range []any{&state, &activities, &originals, &sources, &passkeys} {
			if err := db.Find(rows).Error; err != nil {
				t.Fatal(err)
			}
		}
		data, err := json.Marshal([]any{state, activities, originals, sources, passkeys})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := snapshot(old)
	migrated, closeMigrated, err := openPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrated()
	if after := snapshot(migrated); after != before {
		t.Fatalf("migration changed existing data:\nbefore %s\nafter  %s", before, after)
	}

	checkIndexes := func(table string, expected map[string]string) {
		t.Helper()
		var indexes []struct {
			IndexName string `gorm:"column:indexname"`
			IndexDef  string `gorm:"column:indexdef"`
		}
		if err := migrated.Table("pg_indexes").Where(map[string]any{"schemaname": "public", "tablename": table}).
			Find(&indexes).Error; err != nil {
			t.Fatal(err)
		}
		actual := make(map[string]string, len(indexes))
		for _, index := range indexes {
			actual[index.IndexName] = index.IndexDef
		}
		for name, columns := range expected {
			if !strings.HasSuffix(actual[name], columns) {
				t.Errorf("index %s definition %q, want columns %s", name, actual[name], columns)
			}
		}
	}
	checkIndexes("relay_activities", activityIndexes)
	checkIndexes("relay_sources", map[string]string{"relay_source_activity": "(activity_id, source, source_id)"})
	if migrated.Migrator().HasIndex(&relayActivityRow{}, "relay_activity_started") {
		t.Fatal("old timeline index was not retired")
	}
	for _, constraint := range []string{"relay_sources_activity_id_fkey", "relay_sources_original_id_fkey"} {
		if !migrated.Migrator().HasConstraint(&relaySourceRow{}, constraint) {
			t.Errorf("missing existing constraint %s", constraint)
		}
	}
}

func TestPostgresInvalidConnectionStringOmitsPassword(t *testing.T) {
	_, _, err := openPostgres(t.Context(), "postgres://role:synthetic-password@localhost:invalid/relay")
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") || strings.Contains(err.Error(), "synthetic-password") {
		t.Fatalf("expected a redacted DATABASE_URL error, got %v", err)
	}
}
