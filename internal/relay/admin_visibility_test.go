package relay

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedFeedVisibilityAndBulkDelete(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.ImportLegacy = true, false
	h, cleanup, err := newManagedTest(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(feedBoundaryWorkouts)); result.Code != 204 {
		t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
	}

	send := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, adminOrigin+"/admin/api/activities"+path, strings.NewReader(body))
		req.Header.Set("Origin", adminOrigin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	list := func(query string) listedActivityPage {
		t.Helper()
		response := send("GET", "?"+query, "", 200)
		var page listedActivityPage
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := list("kind=run&year=2026"); page.Total != 5 {
		t.Fatalf("export filtering removed stored runs: %+v", page)
	}
	all := []string{"hike-fast", "hike-slow", "indoor-long", "run-fast", "walk-slow", "yoga-cutoff", "yoga-long", "smoke-run-001"}
	assertFeedIDs(t, h, config.ReadToken, all...)

	send("POST", "/hike-fast/hide", "", 204)
	send("POST", "/hike-fast/hide", "", 204)
	page := list("status=hidden&kind=hike&year=2026")
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != "hike-fast" || !page.Items[0].Hidden {
		t.Fatalf("hidden activity missing from filtered list: %+v", page)
	}
	if page := list("status=active&kind=hike"); page.Total != 2 || len(page.Items) != 2 ||
		page.Items[0].ID != "hike-cutoff" || page.Items[1].ID != "hike-slow" {
		t.Fatalf("hidden activity remained active: %+v", page)
	}
	assertFeedIDs(t, h, config.ReadToken, all[1:]...)

	// Reject an invalid batch before changing any of its known rows.
	send("POST", "/bulk-delete", `{"ids":["walk-slow","unknown"]}`, 404)
	send("POST", "/bulk-delete", `{"ids":[]}`, 400)
	send("POST", "/bulk-delete", `{"ids":[""]}`, 400)
	assertFeedIDs(t, h, config.ReadToken, all[1:]...)

	send("POST", "/bulk-delete", `{"ids":["walk-slow","hike-fast","walk-slow"]}`, 204)
	page = list("status=deleted&year=2026")
	if page.Total != 2 {
		t.Fatalf("expected two deleted activities: %+v", page)
	}
	if page := list("status=hidden"); page.Total != 0 {
		t.Fatalf("deleted activity remained in the hidden tab: %+v", page)
	}
	assertFeedIDs(t, h, config.ReadToken, "hike-slow", "indoor-long", "run-fast", "yoga-cutoff", "yoga-long", "smoke-run-001")

	send("POST", "/hike-fast/show", "", 409)
	send("POST", "/hike-fast/restore", "", 204)
	assertFeedIDs(t, h, config.ReadToken, "hike-slow", "indoor-long", "run-fast", "yoga-cutoff", "yoga-long", "smoke-run-001")
	send("POST", "/hike-fast/show", "", 204)
	send("POST", "/walk-slow/restore", "", 204)
	assertFeedIDs(t, h, config.ReadToken, all...)
}

func TestManagedTCXKindCorrectionSurvivesHealthReimport(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.ImportLegacy = true, false
	h, cleanup, err := newManagedTest(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	patch := func(kind string, want int) {
		t.Helper()
		req := httptest.NewRequest("PATCH", adminOrigin+"/admin/api/activities/smoke-run-001/kind",
			strings.NewReader(`{"kind":"`+kind+`"}`))
		req.Header.Set("Origin", adminOrigin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("set kind %q returned %d, want %d: %s", kind, w.Code, want, w.Body)
		}
	}
	patch("walk", 409)
	patch("yoga", 400)

	file := original{Name: "test.tcx", Data: []byte(sampleTCX)}
	parsed, err := parseTCX(file)
	if err != nil {
		t.Fatal(err)
	}
	merges, err := json.Marshal(map[string]string{parsed.Workouts[0].Key: "smoke-run-001"})
	if err != nil {
		t.Fatal(err)
	}
	content, body := uploadForm(t, "import", file.Name, file.Data, string(merges))
	req := httptest.NewRequest("POST", adminOrigin+"/admin/api/import", body)
	req.Header.Set("Origin", adminOrigin)
	req.Header.Set("Content-Type", content)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 204 {
		t.Fatalf("merge failed: %d %s", w.Code, w.Body)
	}

	assertType := func(kind string) {
		t.Helper()
		var feed activityFeed
		if err := json.Unmarshal(export(t, h), &feed); err != nil {
			t.Fatal(err)
		}
		if len(feed.Activities) != 1 || feed.Activities[0].ID != "smoke-run-001" || feed.Activities[0].Kind != kind {
			t.Fatalf("incorrect exported type: %+v", feed)
		}
		pageReq := httptest.NewRequest("GET", adminOrigin+"/admin/api/activities?kind="+kind, nil)
		pageRes := httptest.NewRecorder()
		h.ServeHTTP(pageRes, pageReq)
		var page listedActivityPage
		if pageRes.Code != 200 || json.Unmarshal(pageRes.Body.Bytes(), &page) != nil ||
			len(page.Items) != 1 || page.Items[0].Kind != kind {
			t.Fatalf("incorrect type filter: %d %s", pageRes.Code, pageRes.Body)
		}
	}
	patch("walk", 204)
	patch("walk", 204)
	assertType("walk")
	reimport := strings.Replace(string(readFixture(t)), "1800", "1740", 1)
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(reimport)); result.Code != 204 {
		t.Fatalf("reimport returned %d: %s", result.Code, result.Body)
	}
	assertType("walk")
	patch("hike", 204)
	assertType("hike")
	patch("run", 204)
	assertType("run")
}

func TestManagedReplayBackfillsOutdoorCycling(t *testing.T) {
	config, c, h := managedForTest(t)
	db, closeDB, err := openPostgres(t.Context(), c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	old := importFile{
		original: original{Name: "health-auto-export.json", Type: "json", Data: []byte(cyclingWorkouts)},
	}
	parsed, err := parseWorkouts(old.Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range parsed {
		if item.Kind == "run" {
			old.Workouts = append(old.Workouts, incoming{Item: item, Key: item.ID})
		}
	}
	if err := store.importFiles(t.Context(), "health", []importFile{old}, nil); err != nil {
		t.Fatal(err)
	}
	assertFeedIDs(t, h, config.ReadToken, "outdoor-run", "smoke-run-001")

	upload := func(body string) {
		t.Helper()
		if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(body)); result.Code != 204 {
			t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
		}
	}
	// A newer version of the existing run is too slow. Replaying the old
	// original should recover the rides and keep that newer run version.
	newer := `{"workouts":[{"id":"outdoor-run","name":"Running","start":"2026-04-02T00:00:00Z","duration":1500,"distance":{"qty":3,"units":"km"}}]}`
	upload(newer)
	upload(cyclingWorkouts)
	assertFeedIDs(t, h, config.ReadToken, "outdoor-ride", "smoke-run-001")
	upload(cyclingWorkouts)
	assertFeedIDs(t, h, config.ReadToken, "outdoor-ride", "smoke-run-001")
}
