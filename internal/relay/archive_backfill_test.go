package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func testArchiveBackfill(t *testing.T) (managedImports, ManagementConfig, http.Handler) {
	t.Helper()
	_, c, feed := managedForTest(t)
	db, closeDB, err := openPostgres(t.Context(), c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return managedImports{postgresStore{db: db, archive: archive}, archive, logger, make(chan struct{}, 1)}, c, feed
}

func seedArchivedTCX(t *testing.T, store postgresStore, file original) string {
	t.Helper()
	parsed, err := parseTCX(file, "")
	if err != nil {
		t.Fatal(err)
	}
	for index := range parsed.Workouts {
		item := &parsed.Workouts[index].Item
		item.BestEfforts, item.AscentMeters, item.AscentEstimated = nil, nil, false
	}
	if err := store.importFiles(t.Context(), "tcx", []importFile{parsed}, nil); err != nil {
		t.Fatal(err)
	}
	return parsed.Workouts[0].Item.ID
}

func archiveJob(t *testing.T, q managedImports, id string) relayImportJob {
	t.Helper()
	var job relayImportJob
	if err := q.store.db.WithContext(t.Context()).Take(&job, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return job
}

func TestArchivedTCXBackfillThroughAdmin(t *testing.T) {
	q, c, feed := testArchiveBackfill(t)
	ctx := t.Context()
	start := syntheticTCXStart
	laps := []tcxLap{{Distance: 10000, Seconds: 3000, Tracks: []tcxTrack{{Points: metricTrack(start, 200, 50, 15, 15)}}}}
	file := timedTCX(laps, start, "")
	file.Data = bytes.Replace(file.Data, []byte(`Sport="Running"`), []byte(`Sport="Walking"`), 1)
	runID := seedArchivedTCX(t, q.store, file)
	if err := q.store.setActivityKind(ctx, runID, "run"); err != nil {
		t.Fatal(err)
	}
	race := activityRace{Name: "Example race", URL: "https://example.test/race"}
	if err := q.store.setActivityRace(ctx, runID, race); err != nil {
		t.Fatal(err)
	}
	hike := syntheticHikeTCX(start.AddDate(0, 0, 1), "Walking", "Source: Zepp Life cloud; sport type=13")
	hikeID := seedArchivedTCX(t, q.store, hike)

	healthStart := start.AddDate(0, 0, 2)
	const healthID = "linked-health"
	oneKM := `{"metrics":{"distance":{"qty":1,"units":"km"}},"elapsedDuration":280}`
	workout := `{"workouts":[{"id":"` + healthID + `","name":"Running","start":"` + healthStart.Format(time.RFC3339) +
		`","distance":{"qty":10,"units":"km"},"duration":3000,"splits":[{"targetDistance":{"qty":1,"units":"km"},"items":[` +
		strings.Repeat(oneKM+",", 4) + oneKM + `]}]}]}`
	if err := q.store.ingestBody(ctx, []byte(workout)); err != nil {
		t.Fatal(err)
	}
	healthTCX := timedTCX([]tcxLap{{Distance: 10000, Seconds: 3000, Tracks: []tcxTrack{{Points: metricTrack(healthStart, 200, 50, 15, 15)}}}}, healthStart, "Source: Mi Fitness cloud; sport type=1")
	seedArchivedTCX(t, q.store, healthTCX)

	c.OpenSetup, c.TCXLimit = true, 1<<20
	admin, err := newAdmin(q.store, c, q.logger)
	if err != nil {
		t.Fatal(err)
	}
	admin.enqueue = q.enqueue
	mux := http.NewServeMux()
	admin.mount(mux)
	do := func(method, path, origin string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, adminOrigin+path, nil)
		req.Header.Set("Origin", origin)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res.Body.Bytes()
	}
	const backfill = "/admin/api/import/backfill"
	if before := do("GET", backfill, "", 200); string(bytes.TrimSpace(before)) != "null" {
		t.Fatalf("unexpected latest task before enqueue: %s", before)
	}
	do("POST", backfill, "https://elsewhere.test", 403)
	var first relayImportJob
	if current := do("POST", backfill, adminOrigin, 202); json.Unmarshal(current, &first) != nil || first.ID == "" {
		t.Fatalf("no job ID: %s", current)
	}
	var duplicate relayImportJob
	if second := do("POST", backfill, adminOrigin, 202); json.Unmarshal(second, &duplicate) != nil || first.ID != duplicate.ID {
		t.Fatalf("duplicate action queued another job: %s", second)
	}
	if job := archiveJob(t, q, first.ID); job.ArchiveUpdated != 0 || job.State != importPending {
		t.Fatalf("unexpected queued job: %+v", job)
	}
	if !q.runOne(ctx) {
		t.Fatal("queued task did not process")
	}
	if job := archiveJob(t, q, first.ID); job.ArchiveUpdated != 3 || job.ArchiveSkipped != 0 || job.State != importDone {
		t.Fatalf("unexpected result: %+v", job)
	}
	if body := do("GET", backfill, "", 200); !bytes.Contains(body, []byte(first.ID)) || !bytes.Contains(body, []byte("Activity updates: 3.")) {
		t.Fatalf("incorrect latest status: %s", body)
	}
	do("GET", "/admin/api/import/"+first.ID, "", 200)

	run := publicTCXTestActivity(t, feed, runID)
	if run.Kind != "run" || !maps.Equal(run.BestEfforts, map[string]int{"5k": 1500, "10k": 3000}) ||
		run.Race == nil || *run.Race != race {
		t.Fatalf("corrected run lost its data: %+v", run)
	}
	if result := publicTCXTestActivity(t, feed, hikeID); result.AscentMeters == nil || *result.AscentMeters != 13 {
		t.Fatalf("archived hike did not receive ascent: %+v", result)
	}
	if result := publicTCXTestActivity(t, feed, healthID); !maps.Equal(result.BestEfforts, map[string]int{"5k": 1400, "10k": 3000}) ||
		result.Source != "health" {
		t.Fatalf("backfill changed the authoritative Health data: %+v", result)
	}
	for _, original := range []original{file, hike, healthTCX} {
		id := archiveName(original).ID
		_, reader, err := q.store.download(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if raw, err := io.ReadAll(reader); err != nil || !bytes.Equal(raw, original.Data) {
			t.Fatalf("original was changed: %v", err)
		}
		var sources int64
		if err := q.store.db.WithContext(ctx).Model(&relaySourceRow{}).Where("original_id = ?", id).Count(&sources).Error; err != nil || sources != 1 {
			t.Fatalf("source link was changed: %d %v", sources, err)
		}
	}
	retry, err := q.enqueue(ctx, importRequest{Source: archiveTCXBackfill, Limit: c.TCXLimit}, nil)
	if err != nil || !q.runOne(ctx) {
		t.Fatalf("archive retry did not complete: %v", err)
	}
	if job := archiveJob(t, q, retry); job.ArchiveUpdated != 0 || job.ArchiveSkipped != 0 || job.State != importDone {
		t.Fatalf("completed retry was not idempotent: %+v", job)
	}
}

func TestArchivedTCXBackfillCheckpointsAndLetsUploadsRun(t *testing.T) {
	q, _, feed := testArchiveBackfill(t)
	ctx := t.Context()
	start := syntheticTCXStart
	seed := func(n int) {
		t.Helper()
		for index := range n {
			raw := fmt.Sprintf("missing archive %d", index)
			file := archiveName(original{Name: "test.tcx", Type: "tcx", Data: []byte(raw)})
			item := activity{ID: raw, Kind: "hike", Date: start.Add(time.Duration(index) * time.Hour), DistanceKM: 4, DurationMinutes: 60}
			if err := q.store.write(ctx, func(tx *gorm.DB) (bool, error) {
				if err := tx.Create(&file).Error; err != nil {
					return false, err
				}
				if _, err := upsertActivity(tx, item); err != nil {
					return false, err
				}
				link := relaySourceRow{Source: "tcx", SourceID: item.ID, ActivityID: item.ID, OriginalID: file.ID}
				return false, tx.Omit("Activity", "Original").Create(&link).Error
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(archiveBatchSize + 1)
	id, err := q.enqueue(ctx, importRequest{Source: archiveTCXBackfill, Limit: 1 << 20}, nil)
	if err != nil || !q.runOne(ctx) {
		t.Fatalf("first batch failed: %v", err)
	}
	first := archiveJob(t, q, id)
	if first.State != importPending || first.ArchiveCursor == "" || first.ArchiveSkipped != archiveBatchSize {
		t.Fatalf("stored checkpoint: %+v", first)
	}
	uploadID, err := q.enqueue(ctx, importRequest{Source: "health", Limit: 4096},
		[]byte(`{"workouts":[{"id":"later-health","name":"Hiking","start":"2026-02-01T00:00:00Z","duration":1200,"distance":{"qty":4,"units":"km"}}]}`))
	if err != nil || !q.runOne(ctx) {
		t.Fatalf("could not process a queued upload between batches: %v", err)
	}
	if upload := archiveJob(t, q, uploadID); upload.State != importDone {
		t.Fatalf("backfill ran ahead of waiting upload: %+v", upload)
	}
	if published := publicTCXTestActivity(t, feed, "later-health"); published.Source != "health" {
		t.Fatalf("unexpected Health source: %+v", published)
	}
	if !q.runOne(ctx) {
		t.Fatal("backfill did not continue")
	}
	if final := archiveJob(t, q, id); final.State != importDone || final.ArchiveSkipped != archiveBatchSize+1 || final.ArchiveUpdated != 0 {
		t.Fatalf("backfill lost its checkpoint: %+v", final)
	}
}

type changeLinkOnArchiveRead struct {
	objectArchive
	change func() error
}

func (r changeLinkOnArchiveRead) get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := r.change(); err != nil {
		return nil, err
	}
	return r.objectArchive.get(ctx, key)
}

func TestArchivedTCXBackfillDoesNotWriteFromStaleLink(t *testing.T) {
	q, _, feed := testArchiveBackfill(t)
	ctx := t.Context()
	file := syntheticHikeTCX(syntheticTCXStart, "Hiking", "")
	id := seedArchivedTCX(t, q.store, file)
	archived := archiveName(file)
	replacement := archiveName(original{Name: "replacement.tcx", Type: "tcx", Data: []byte("different original")})
	q.store.archive = changeLinkOnArchiveRead{q.store.archive, func() error {
		return q.store.write(ctx, func(tx *gorm.DB) (bool, error) {
			if err := tx.Create(&replacement).Error; err != nil {
				return false, err
			}
			return false, tx.Model(&relaySourceRow{}).Where("activity_id = ?", id).Update("original_id", replacement.ID).Error
		})
	}}
	jobID, err := q.enqueue(ctx, importRequest{Source: archiveTCXBackfill, Limit: 1 << 20}, nil)
	if err != nil {
		t.Fatal(err)
	}
	job, err := q.claim(ctx)
	if err != nil || job.ID != jobID {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if err := q.store.backfillArchivedOriginal(ctx, &job, archived); err != nil {
		t.Fatal(err)
	}
	if item := publicTCXTestActivity(t, feed, id); item.AscentMeters != nil {
		t.Fatalf("stale archive changed the activity: %+v", item)
	}
	if job.ArchiveUpdated != 0 || job.ArchiveSkipped != 0 {
		t.Fatalf("stale operation should have no effect: %+v", job)
	}
}
