package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minio/minio-go/v7"
)

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("upload worker did not finish")
}

func TestReadStagedImportPreservesReadErrorsAndLargeLimits(t *testing.T) {
	body, err := readStagedImport(io.NopCloser(strings.NewReader("upload")), math.MaxInt64)
	if err != nil || string(body) != "upload" {
		t.Fatalf("read with maximum limit: %q, %v", body, err)
	}
	if _, err := readStagedImport(io.NopCloser(strings.NewReader("upload")), 2); !errors.Is(err, errImportLimit) {
		t.Fatalf("expected the upload limit, got %v", err)
	}
	disconnected := errors.New("temporary archive read failure")
	if _, err := readStagedImport(io.NopCloser(iotest.ErrReader(disconnected)), 10); !errors.Is(err, disconnected) {
		t.Fatalf("expected a retryable storage error, got %v", err)
	}
}

func TestDiskWorkerProcessesRecoveredUpload(t *testing.T) {
	config := testConfig(t)
	dir := filepath.Join(config.DataDir, "pending")
	if err := makeDirectory(dir); err != nil {
		t.Fatal(err)
	}
	q := diskImports{directory: dir}
	if _, err := q.enqueue(t.Context(), importRequest{}, readFixture(t)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h, err := NewWithWorker(ctx, config, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return bytes.Contains(export(t, h), []byte(blogActivityID([]byte("writer"), "smoke-run-001")))
	})
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader("{}")); result.Code != http.StatusBadRequest {
		t.Fatalf("invalid upload returned %d", result.Code)
	}
	duplicate := strings.Replace(string(readFixture(t)), "smoke-run-001", "same-start", 1)
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(duplicate)); result.Code != http.StatusAccepted {
		t.Fatalf("scheduled upload returned %d", result.Code)
	}
	eventually(t, func() bool {
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		return err == nil && len(files) == 0
	})
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")
}

func TestExistingZeppActivityRefreshesMetadata(t *testing.T) {
	_, config, _ := managedForTest(t)
	db, closeDB, err := openPostgres(t.Context(), config.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(config)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	body := zeppTCX("Walking", "13", 540)
	legacy, err := parseTCX(original{Name: "old.tcx", Data: []byte(body)}, "")
	if err != nil {
		t.Fatal(err)
	}
	legacy.Workouts[0].Item.Kind, legacy.Workouts[0].Item.Title = "walk", "Walking"
	if err := store.importFiles(t.Context(), "tcx", []importFile{legacy}, nil); err != nil {
		t.Fatal(err)
	}
	updated, err := parseTCX(original{
		Name: "updated.tcx", Data: []byte(strings.Replace(body, "</Notes>", "\nDevice: Example watch</Notes>", 1)),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	preview, err := store.preview(t.Context(), []importFile{updated})
	if err != nil || len(preview) != 1 || !preview[0].Duplicate || !preview[0].MetadataUpdate {
		t.Fatalf("existing Zepp archive should be eligible for a metadata update: %+v, %v", preview, err)
	}
	for _, file := range []importFile{updated, updated, legacy} {
		if err := store.importFiles(t.Context(), "tcx", []importFile{file}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []importFile{updated, legacy} {
		preview, err = store.preview(t.Context(), []importFile{file})
		if err != nil || len(preview) != 1 || !preview[0].Duplicate || preview[0].MetadataUpdate {
			t.Fatalf("matching metadata and an older archive should remain duplicates: %+v, %v", preview, err)
		}
	}
	snapshot, err := store.loadFeed(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var feed activityFeed
	if err := json.Unmarshal(snapshot.body, &feed); err != nil || len(feed.Activities) != 2 {
		t.Fatalf("expected one reclassified hike: %+v, %v", feed, err)
	}
	if health := feed.Activities[1]; health.ID != "smoke-run-001" || health.Source != "health" {
		t.Fatalf("expected the existing health workout: %+v", health)
	}
	got := feed.Activities[0]
	if got.ID != legacy.Workouts[0].Key || !strings.HasSuffix(got.ID, "-walk") || got.Kind != "hike" || got.Source != "zepp" ||
		got.DeviceName != "Example watch" || got.DistanceKM != 0.54 || len(got.Route) != 2 {
		t.Fatalf("unexpected refreshed activity: %+v", got)
	}
}

func TestManagedWorkerRecoversHealthAndTracksTCX(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.ImportLegacy = true, false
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
	queue := managedImports{store: postgresStore{db: db, archive: archive}, objects: archive}
	health := strings.Replace(string(readFixture(t)), "smoke-run-001", "same-start", 1)
	id, err := queue.enqueue(ctx, importRequest{Source: "health", Limit: config.MaxBodyBytes}, []byte(health))
	if err != nil {
		t.Fatal(err)
	}
	h, cleanup, err := NewManaged(ctx, config, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	readStatus := func(path string) string {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest("GET", adminOrigin+path, nil))
		var result relayImportJob
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &result) != nil {
			t.Fatalf("status returned %d: %s", resp.Code, resp.Body)
		}
		return result.State
	}
	eventually(t, func() bool {
		return readStatus("/admin/api/import/"+id) == importDone
	})
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")

	moved := `{"workouts":[{"id":"same-start","name":"Yoga","start":"2026-04-05T09:00:00Z","duration":120}]}`
	movedID, err := queue.enqueue(ctx, importRequest{Source: "health", Limit: config.MaxBodyBytes}, []byte(moved))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return readStatus("/admin/api/import/"+movedID) == importDone })
	var unchanged blogFeed
	if err := json.Unmarshal(export(t, h), &unchanged); err != nil || len(unchanged.Activities) != 1 ||
		unchanged.Activities[0].Kind != "run" || unchanged.Activities[0].Date != "2026-03-04" {
		t.Fatalf("replayed alias overwrote the canonical activity: %+v, %v", unchanged, err)
	}
	var alias relaySourceRow
	if err := db.Where(&relaySourceRow{Source: "health", SourceID: "same-start"}).Take(&alias).Error; err != nil ||
		alias.OriginalID != archiveName(original{Data: []byte(moved)}).ID {
		t.Fatalf("updated original was not attached: %+v, %v", alias, err)
	}

	upload := func(data string) string {
		content, body := uploadForm(t, "import", "workout.tcx", []byte(data), "")
		req := httptest.NewRequest("POST", adminOrigin+"/admin/api/import", body)
		req.Header.Set("Origin", adminOrigin)
		req.Header.Set("Content-Type", content)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusAccepted || resp.Header().Get("Location") == "" {
			t.Fatalf("upload returned %d: %s", resp.Code, resp.Body)
		}
		return resp.Header().Get("Location")
	}
	// Same instant, different UTC offset and source. The existing entry remains canonical.
	exact := strings.NewReplacer("2026-03-03T23:01:00Z", "2026-03-04T07:00:00+08:00", `Sport="Running"`, `Sport="Biking"`).Replace(sampleTCX)
	content, body := uploadForm(t, "preview", "workout.tcx", []byte(exact), "")
	previewReq := httptest.NewRequest("POST", adminOrigin+"/admin/api/import/preview", body)
	previewReq.Header.Set("Origin", adminOrigin)
	previewReq.Header.Set("Content-Type", content)
	previewResp := httptest.NewRecorder()
	h.ServeHTTP(previewResp, previewReq)
	var preview struct {
		Activities []previewItem
	}
	if previewResp.Code != http.StatusOK || json.Unmarshal(previewResp.Body.Bytes(), &preview) != nil ||
		len(preview.Activities) != 1 || preview.Activities[0].SameStart == nil ||
		preview.Activities[0].SameStart.ID != "smoke-run-001" || len(preview.Activities[0].Matches) != 0 {
		t.Fatalf("an existing start must take precedence in the preview: %d %s", previewResp.Code, previewResp.Body)
	}
	path := upload(exact)
	eventually(t, func() bool { return readStatus(path) == importDone })
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")
	var tcx relaySourceRow
	if err := db.Where(&relaySourceRow{Source: "tcx"}).Take(&tcx).Error; err != nil || tcx.ActivityID != "smoke-run-001" {
		t.Fatalf("duplicate source not linked to canonical activity: %+v, %v", tcx, err)
	}
	badRequest := httptest.NewRequest("POST", adminOrigin+"/admin/api/import", strings.NewReader("{}"))
	badRequest.Header.Set("Origin", adminOrigin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, badRequest)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-multipart import returned %d", w.Code)
	}
	missing := httptest.NewRecorder()
	h.ServeHTTP(missing, httptest.NewRequest("GET", adminOrigin+"/admin/api/import/missing", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown import returned %d", missing.Code)
	}
	invalidHealth, err := queue.enqueue(ctx, importRequest{Source: "health", Limit: config.MaxBodyBytes}, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return readStatus("/admin/api/import/"+invalidHealth) == importFailed })
	bad := upload("not TCX")
	eventually(t, func() bool { return readStatus(bad) == importFailed })
	eventually(t, func() bool {
		for item := range archive.client.ListObjects(ctx, archive.bucket, minio.ListObjectsOptions{Prefix: "pending/"}) {
			if item.Err != nil {
				t.Fatal(item.Err)
			}
			return false
		}
		return true
	})
}

func TestManagedUploadSurvivesRepeatedArchiveFailures(t *testing.T) {
	config, c, _ := managedForTest(t)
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
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	queue := managedImports{store: postgresStore{db: db, archive: unavailableArchive{}}, objects: archive, logger: logger}
	handler := relayMux(config, logger, queue.store, queue.enqueue)
	const payload = `{"workouts":[{"id":"retried-upload","name":"Yoga","start":"2026-05-06T11:00:00Z","duration":120}]}`
	result := request(handler, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(payload))
	if result.Code != http.StatusAccepted {
		t.Fatalf("upload returned %d: %s", result.Code, result.Body)
	}

	var job relayImportJob
	delays := []time.Duration{2, 4, 8, 16, 32, 60, 60}
	for i, seconds := range delays {
		before := time.Now()
		if queue.runOne(ctx) {
			t.Fatalf("archive failure unexpectedly finished attempt %d", i+1)
		}
		if err := db.Take(&job).Error; err != nil {
			t.Fatal(err)
		}
		delay := seconds * time.Second
		if job.State != importPending || job.Attempts != i+1 ||
			job.ReadyAt.Before(before.Add(delay)) || job.ReadyAt.After(time.Now().Add(delay)) {
			t.Fatalf("attempt %d did not stay pending with a %s backoff: %+v", i+1, delay, job)
		}
		if err := db.Model(&job).Update("ready_at", time.Now().Add(-time.Second)).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := archive.client.StatObject(ctx, c.Bucket, job.key(), minio.StatObjectOptions{}); err != nil {
		t.Fatalf("staged upload lost after retries: %v", err)
	}
	assertFeedIDs(t, handler, config.ReadToken, "smoke-run-001")

	queue.store.archive = archive
	if !queue.runOne(ctx) {
		t.Fatal("upload did not finish after storage recovered")
	}
	if err := db.Take(&job).Error; err != nil || job.State != importDone {
		t.Fatalf("recovered job: %+v, %v", job, err)
	}
	if !bytes.Contains(export(t, handler), []byte(blogActivityID([]byte("writer"), "retried-upload"))) {
		t.Fatal("recovered activity was not published")
	}
	for item := range archive.client.ListObjects(ctx, c.Bucket, minio.ListObjectsOptions{Prefix: "pending/"}) {
		t.Fatalf("staged object was not cleaned up: %+v", item)
	}
}

func TestStartIndexMigrationKeepsDuplicateOriginals(t *testing.T) {
	db, cleanup, err := openPostgres(t.Context(), databaseForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := db.Migrator().DropIndex(&uniqueActivityStart{}, "relay_activity_unique_start"); err != nil {
		t.Fatal(err)
	}
	timeKey := time.Date(2026, 4, 1, 1, 2, 3, 0, time.UTC)
	for _, row := range []any{
		&relayActivityRow{ID: "hidden", Started: timeKey, Kind: "run", Data: []byte("{}"), Hidden: true},
		&relayActivityRow{ID: "visible", Started: timeKey, Kind: "ride", Data: []byte("{}")},
		&relayOriginalRow{ID: "source", Key: "json/source", Name: "source.json", Type: "json"},
		&relaySourceRow{Source: "health", SourceID: "hidden", ActivityID: "hidden", OriginalID: "source"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := migratePostgres(t.Context(), db, true); err != nil {
		t.Fatal(err)
	}
	var rows []relayActivityRow
	if err := db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != "visible" {
		t.Fatalf("unexpected canonical activity: %+v, %v", rows, err)
	}
	var link relaySourceRow
	if err := db.Take(&link).Error; err != nil || link.ActivityID != "visible" || link.OriginalID != "source" {
		t.Fatalf("original link was lost: %+v, %v", link, err)
	}
	if err := db.Create(&relayActivityRow{ID: "new", Started: timeKey, Kind: "walk", Data: []byte("{}")}).Error; err == nil {
		t.Fatal("duplicate timestamp bypassed database index")
	}
}

func TestManagedUploadRespondsBeforeActivityStoreUnlocks(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.ImportLegacy = false
	h, cleanup, err := NewManaged(t.Context(), config, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			cleanup()
		}
	}()

	db, closeDB, err := openPostgres(t.Context(), c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	tx := db.Begin()
	defer tx.Rollback()
	if err := lockRelayState(tx); err != nil {
		t.Fatal(err)
	}
	payload := `{"workouts":[{"id":"queued-only","name":"Yoga","start":"2026-05-06T11:00:00Z","duration":120}]}`
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		result <- request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(payload))
	}()
	select {
	case w := <-result:
		if w.Code != http.StatusAccepted {
			t.Fatalf("expected queue acceptance, got %d %s", w.Code, w.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upload waited on the activity transaction")
	}
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")
	var job relayImportJob
	eventually(t, func() bool { return db.Take(&job).Error == nil && job.Attempts == 1 })
	cleanup()
	stopped = true
	if err := db.Take(&job).Error; err != nil || job.State != importPending || job.ReadyAt.After(time.Now()) {
		t.Fatalf("graceful shutdown did not release the lease: %+v, %v", job, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	restarted, stopRestarted, err := NewManaged(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer stopRestarted()
	eventually(t, func() bool {
		return bytes.Contains(export(t, restarted), []byte(blogActivityID([]byte("writer"), "queued-only")))
	})
}
