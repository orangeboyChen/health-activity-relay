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
	h, cleanup, err := NewManaged(t.Context(), config, c, slog.Default())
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
	if page := list("kind=run&year=2026"); page.Total != 4 {
		t.Fatalf("export filtering removed stored runs: %+v", page)
	}
	all := []string{"hike-fast", "indoor-long", "run-fast", "walk-fast", "yoga-long", "smoke-run-001"}
	assertFeedIDs(t, h, config.ReadToken, all...)

	send("POST", "/hike-fast/hide", "", 204)
	send("POST", "/hike-fast/hide", "", 204)
	page := list("status=hidden&kind=hike&year=2026")
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != "hike-fast" || !page.Items[0].Hidden {
		t.Fatalf("hidden activity missing from filtered list: %+v", page)
	}
	if page := list("status=active&kind=hike"); page.Total != 1 || page.Items[0].ID != "hike-slow" {
		t.Fatalf("hidden activity remained active: %+v", page)
	}
	assertFeedIDs(t, h, config.ReadToken, all[1:]...)

	// Reject an invalid batch before changing any of its known rows.
	send("POST", "/bulk-delete", `{"ids":["walk-fast","unknown"]}`, 404)
	send("POST", "/bulk-delete", `{"ids":[]}`, 400)
	send("POST", "/bulk-delete", `{"ids":[""]}`, 400)
	assertFeedIDs(t, h, config.ReadToken, all[1:]...)

	send("POST", "/bulk-delete", `{"ids":["walk-fast","hike-fast","walk-fast"]}`, 204)
	page = list("status=deleted&year=2026")
	if page.Total != 2 {
		t.Fatalf("expected two deleted activities: %+v", page)
	}
	if page := list("status=hidden"); page.Total != 0 {
		t.Fatalf("deleted activity remained in the hidden tab: %+v", page)
	}
	assertFeedIDs(t, h, config.ReadToken, "indoor-long", "run-fast", "yoga-long", "smoke-run-001")

	send("POST", "/hike-fast/show", "", 409)
	send("POST", "/hike-fast/restore", "", 204)
	assertFeedIDs(t, h, config.ReadToken, "indoor-long", "run-fast", "yoga-long", "smoke-run-001")
	send("POST", "/hike-fast/show", "", 204)
	send("POST", "/walk-fast/restore", "", 204)
	assertFeedIDs(t, h, config.ReadToken, all...)
}
