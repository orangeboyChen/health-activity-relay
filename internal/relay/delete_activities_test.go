package relay

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestDeleteWorkoutKeepsSharedJSONUntilLastReference(t *testing.T) {
	config, c, h := managedForTest(t)
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	body := []byte(`{"workouts":[
		{"id":"shared-run","name":"Running","start":"2026-06-01T09:00:00Z","duration":1800,"distance":{"qty":5,"units":"km"}},
		{"id":"shared-afternoon-run","name":"Running","start":"2026-06-01T12:00:00Z","duration":1800,"distance":{"qty":5,"units":"km"}}
	]}`)
	if err := store.ingestBody(ctx, body); err != nil {
		t.Fatal(err)
	}
	object := archiveName(original{Type: "json", Data: body})
	if err := store.deleteActivities(ctx, []string{"shared-run"}); err != nil {
		t.Fatal(err)
	}
	var sources []relaySourceRow
	if err := db.Where(&relaySourceRow{OriginalID: object.ID}).Find(&sources).Error; err != nil ||
		len(sources) != 1 || sources[0].ActivityID != "shared-afternoon-run" {
		t.Fatalf("expected only the remaining workout to reference the JSON: %+v, %v", sources, err)
	}
	if worked, err := store.removeUnusedOriginal(ctx); err != nil || worked {
		t.Fatalf("a referenced file must not enter the cleanup queue: %v, %v", worked, err)
	}
	_, originalData, err := store.download(ctx, object.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(originalData)
	originalData.Close()
	if err != nil || !bytes.Equal(data, body) {
		t.Fatalf("shared upload was changed: %s, %v", data, err)
	}
	assertFeedIDs(t, h, config.ReadToken, "shared-afternoon-run", "smoke-run-001")

	// Reimport while the object is still queued for deletion.
	if err := store.deleteActivities(ctx, []string{"shared-afternoon-run"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ingestBody(ctx, body); err != nil {
		t.Fatal(err)
	}
	if worked, err := store.removeUnusedOriginal(ctx); err != nil || worked {
		t.Fatalf("cleanup must not remove a newly referenced file: %v, %v", worked, err)
	}
	assertFeedIDs(t, h, config.ReadToken, "shared-afternoon-run", "shared-run", "smoke-run-001")

	if err := store.deleteActivities(ctx, []string{"shared-run", "shared-afternoon-run"}); err != nil {
		t.Fatal(err)
	}
	store.archive = unavailableArchive{}
	if worked, err := store.removeUnusedOriginal(ctx); err == nil || !worked {
		t.Fatalf("expected an archive failure to schedule a retry: %v, %v", worked, err)
	}
	var retry relayArchiveDeletion
	if err := db.Take(&retry).Error; err != nil || retry.Key != object.Key {
		t.Fatalf("failed cleanup was lost: %+v, %v", retry, err)
	}
	if err := db.Model(&retry).Update("ready_at", "2020-01-01T00:00:00Z").Error; err != nil {
		t.Fatal(err)
	}
	store.archive = archive
	if worked, err := store.removeUnusedOriginal(ctx); err != nil || !worked {
		t.Fatalf("expected to remove the unreferenced archive: %v, %v", worked, err)
	}
	if exists, err := archive.exists(ctx, object.Key); err != nil || exists {
		t.Fatalf("unreferenced archive survived: %v, %v", exists, err)
	}
}

func TestManagedStartupPurgesDeletedZeppBeforeReimport(t *testing.T) {
	config, c, h := managedForTest(t)
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	// Pick a start distinct from the legacy Apple Health fixture.
	body := strings.ReplaceAll(zeppTCX("Running", "1", 4990), "2026-03-03", "2026-03-04")
	file, err := parseTCX(original{Name: "zepp.tcx", Data: []byte(body)}, "")
	if err != nil {
		t.Fatal(err)
	}
	workout := file.Workouts[0]
	if err := store.importFiles(ctx, "tcx", []importFile{file}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&relayActivityRow{ID: workout.Item.ID}).Update("deleted", true).Error; err != nil {
		t.Fatal(err)
	}
	object := archiveName(file.original)
	if err := archive.remove(ctx, object.Key); err != nil {
		t.Fatal(err)
	}
	// Older releases left superseded originals without any source links.
	orphan, err := store.storeOriginal(db, original{Name: "superseded.tcx", Type: "tcx", Data: []byte(body + "\n")})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&orphan).Error; err != nil {
		t.Fatal(err)
	}
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")
	c.ImportLegacy = false
	h, stop, err := NewManaged(ctx, config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := db.Take(&relayActivityRow{ID: workout.Item.ID}).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("startup did not purge the tombstone: %v", err)
	}
	preview, err := store.preview(ctx, []importFile{file})
	if err != nil || len(preview) != 1 || preview[0].Duplicate || preview[0].SameStart != nil {
		t.Fatalf("startup left a stale import match: %+v, %v", preview, err)
	}
	if _, _, err := store.download(ctx, orphan.ID); !errors.Is(err, errNotFound) {
		t.Fatalf("superseded original stayed downloadable after startup: %v", err)
	}
	eventually(t, func() bool {
		exists, err := archive.exists(ctx, orphan.Key)
		return err == nil && !exists &&
			errors.Is(db.Take(&relayArchiveDeletion{Key: object.Key}).Error, gorm.ErrRecordNotFound)
	})
	if err := store.importFiles(ctx, "tcx", []importFile{file}, nil); err != nil {
		t.Fatal(err)
	}
	assertFeedIDs(t, h, config.ReadToken, workout.Item.ID, "smoke-run-001")

	// An active activity whose file disappeared can recover it from an
	// identical upload without replacing the activity.
	if err := archive.remove(ctx, object.Key); err != nil {
		t.Fatal(err)
	}
	if err := store.importFiles(ctx, "tcx", []importFile{file}, nil); err != nil {
		t.Fatal(err)
	}
	if exists, err := archive.exists(ctx, object.Key); err != nil || !exists {
		t.Fatalf("reimport did not repair the missing archive: %v, %v", exists, err)
	}
}

func TestSupersededUploadCleanupKeepsSharedJSONAndReplayOrder(t *testing.T) {
	config, c, h := managedForTest(t)
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	const morning = `{"id":"morning","name":"Running","start":"2026-06-01T09:00:00Z","duration":1800,"distance":{"qty":5,"units":"km"}}`
	const afternoon = `{"id":"afternoon","name":"Running","start":"2026-06-01T12:00:00Z","duration":1800,"distance":{"qty":5,"units":"km"}}`
	includeWorkouts := func(workouts string) []byte { return []byte(`{"workouts":[` + workouts + `]}`) }
	initial := includeWorkouts(morning + "," + afternoon)
	newMorning := includeWorkouts(strings.Replace(morning, `"qty":5`, `"qty":6`, 1))
	newAfternoon := includeWorkouts(afternoon)
	old := archiveName(original{Type: "json", Data: initial})
	if err := store.ingestBody(ctx, initial); err != nil {
		t.Fatal(err)
	}
	if err := store.ingestBody(ctx, newMorning); err != nil {
		t.Fatal(err)
	}
	if _, data, err := store.download(ctx, old.ID); err != nil {
		t.Fatalf("replacement removed an original still used by another workout: %v", err)
	} else {
		data.Close()
	}
	if err := store.ingestBody(ctx, newAfternoon); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.download(ctx, old.ID); !errors.Is(err, errNotFound) {
		t.Fatalf("unreferenced original stayed downloadable: %v", err)
	}
	if worked, err := store.removeUnusedOriginal(ctx); err != nil || !worked {
		t.Fatalf("expected cleanup for the superseded upload: %v, %v", worked, err)
	}
	if exists, err := archive.exists(ctx, old.Key); err != nil || exists {
		t.Fatalf("superseded object stayed in RustFS: %v, %v", exists, err)
	}
	if err := store.ingestBody(ctx, initial); err != nil {
		t.Fatal(err)
	}
	var link relaySourceRow
	if err := db.Take(&link, &relaySourceRow{Source: "health", SourceID: "morning"}).Error; err != nil ||
		link.OriginalID != archiveName(original{Type: "json", Data: newMorning}).ID {
		t.Fatalf("older upload replaced the current original after archive cleanup: %+v, %v", link, err)
	}
	assertFeedIDs(t, h, config.ReadToken, "afternoon", "morning", "smoke-run-001")
}
