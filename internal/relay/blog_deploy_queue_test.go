package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

func pendingBlogRevision(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var pending relayBlogDeployRequest
	err := db.WithContext(t.Context()).Take(&pending, blogDeployRequestID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal(err)
	}
	return pending.Revision
}

func TestHealthUploadsQueueDeploymentsForBlogFeedChanges(t *testing.T) {
	config, managed, _ := managedForTest(t)
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, managed.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(managed)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := postgresStore{db: db, archive: archive, blogFeedKey: []byte(config.IngestToken)}
	queue := managedImports{store: store, objects: archive, logger: logger}
	mux := relayMux(config, logger, store, queue.enqueue)
	upload := func(id, start string, duration int, extra string) {
		t.Helper()
		body := fmt.Sprintf(`{"workouts":[{"id":%q,"name":"Yoga","start":%q,"duration":%d%s}]}`, id, start, duration, extra)
		result := request(mux, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(body))
		if result.Code != http.StatusAccepted || !queue.runOne(ctx) {
			t.Fatalf("could not process queued upload: %d %s", result.Code, result.Body)
		}
	}

	const id, date = "new-yoga", "2026-04-01T14:00:00Z"
	if pendingBlogRevision(t, db) != "" {
		t.Fatal("startup archive import queued a deployment")
	}
	upload("filtered", "2026-04-01T13:00:00Z", 30, "")
	if pendingBlogRevision(t, db) != "" {
		t.Fatal("filtered activity queued a deployment")
	}
	upload(id, date, 120, "")
	initial := pendingBlogRevision(t, db)
	if initial == "" {
		t.Fatal("new public activity did not queue a deployment")
	}

	upload(id, date, 120, "")
	upload(id, date, 120, `,"placeEn":"Private place label"`)
	upload(id, "2026-04-01T14:01:00Z", 120, `,"placeEn":"Private place label"`)
	if got := pendingBlogRevision(t, db); got != initial {
		t.Fatal("duplicate or private-only update changed the pending deployment")
	}
	upload(id, date, 240, "")
	updated := pendingBlogRevision(t, db)
	if updated == "" || updated == initial {
		t.Fatal("public duration update did not queue a deployment")
	}

	if err := db.Model(&relayActivityRow{ID: id}).Update("hidden", true).Error; err != nil {
		t.Fatal(err)
	}
	upload(id, date, 360, "")
	if got := pendingBlogRevision(t, db); got != updated {
		t.Fatal("update to a hidden activity changed the pending deployment")
	}
	if err := db.Model(&relayActivityRow{ID: id}).Update("hidden", false).Error; err != nil {
		t.Fatal(err)
	}
	upload(id, date, 25, "")
	if got := pendingBlogRevision(t, db); got == "" || got == updated {
		t.Fatal("activity leaving the public feed did not queue a deployment")
	}

	upload(id, date, 480, "")
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"workflow_runs":[]}`)
			return
		}
		feed := request(mux, http.MethodGet, "/activities.json", config.ReadToken, "", nil)
		if feed.Code != http.StatusOK || !bytes.Contains(feed.Body.Bytes(), []byte(`"durationMinutes":8`)) {
			t.Errorf("GitHub could not read the committed update: %d %s", feed.Code, feed.Body)
		}
		_, _ = io.WriteString(w, `{"workflow_run_id":10}`)
	}))
	defer github.Close()
	blog, err := newBlogDeployment(testBlogRepo, testBlogToken)
	if err != nil {
		t.Fatal(err)
	}
	blog.api = github.URL + "/"
	// A new worker can deliver the pending deployment using only PostgreSQL.
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runBlogDeployWorker(workerCtx, db, blog, logger)
	}()
	defer func() {
		stop()
		<-done
	}()
	eventually(t, func() bool { return pendingBlogRevision(t, db) == "" })
}

func TestPendingBlogDeploymentWaitsAndPreservesConcurrentUpdates(t *testing.T) {
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, databaseForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	blog, err := newBlogDeployment(testBlogRepo, testBlogToken)
	if err != nil {
		t.Fatal(err)
	}
	var active, fail atomic.Bool
	var dispatches atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			if dispatches.Add(1) == 1 {
				if err := dispatchPendingBlogDeployment(ctx, db, blog); err != nil {
					t.Errorf("another worker should skip the dispatch lock: %v", err)
				}
				if err := queueBlogDeployment(db.WithContext(ctx)); err != nil {
					t.Errorf("could not queue a concurrent update: %v", err)
				}
			}
			_, _ = fmt.Fprintf(w, `{"workflow_run_id":%d}`, 10+dispatches.Load())
		case fail.Load():
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/runs/11":
			_, _ = io.WriteString(w, `{"id":11,"status":"completed"}`)
		case active.Load():
			_, _ = io.WriteString(w, `{"workflow_runs":[{"id":9,"status":"in_progress"}]}`)
		default:
			_, _ = io.WriteString(w, `{"workflow_runs":[]}`)
		}
	}))
	defer github.Close()
	blog.api = github.URL + "/"
	dispatch := func() error { return dispatchPendingBlogDeployment(ctx, db, blog) }
	if err := queueBlogDeployment(db.WithContext(ctx)); err != nil {
		t.Fatal(err)
	}
	first := pendingBlogRevision(t, db)
	active.Store(true)
	if err := dispatch(); err != nil || dispatches.Load() != 0 || pendingBlogRevision(t, db) != first {
		t.Fatalf("active deployment should leave the request pending: %v", err)
	}
	active.Store(false)
	fail.Store(true)
	if err := dispatch(); err == nil || dispatches.Load() != 0 || pendingBlogRevision(t, db) != first {
		t.Fatalf("GitHub failure should leave the request pending: %v", err)
	}
	fail.Store(false)
	if err := dispatch(); err != nil || dispatches.Load() != 1 {
		t.Fatalf("expected one dispatch after GitHub recovered: %v", err)
	}
	if current := pendingBlogRevision(t, db); current == "" || current == first {
		t.Fatal("dispatch acknowledged a newer revision")
	}
	if err := dispatch(); err != nil || dispatches.Load() != 2 || pendingBlogRevision(t, db) != "" {
		t.Fatalf("expected a follow-up dispatch for the newer revision: %v", err)
	}
	if err := dispatch(); err != nil || dispatches.Load() != 2 {
		t.Fatalf("empty queue dispatched again: %v", err)
	}
}
