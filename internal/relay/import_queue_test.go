package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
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
	eventually(t, func() bool { return bytes.Contains(export(t, h), []byte("smoke-run-001")) })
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
	exact := strings.ReplaceAll(sampleTCX, "2026-03-03T23:01:00Z", "2026-03-04T07:00:00+08:00")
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
	if err := migratePostgres(t.Context(), db); err != nil {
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
	defer cleanup()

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
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return bytes.Contains(export(t, h), []byte("queued-only")) })
}
