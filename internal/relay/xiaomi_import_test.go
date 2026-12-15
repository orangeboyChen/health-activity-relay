package relay

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestXiaomiTCXImportAndMetadataRefresh(t *testing.T) {
	t.Run("new archive", func(t *testing.T) { checkXiaomiTCXImportAndMetadataRefresh(t, false) })
	t.Run("retired archive", func(t *testing.T) { checkXiaomiTCXImportAndMetadataRefresh(t, true) })
}

func checkXiaomiTCXImportAndMetadataRefresh(t *testing.T, retired bool) {
	t.Helper()
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.ImportLegacy = true, false
	h, stop, err := NewManaged(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	body := strings.ReplaceAll(sampleTCX, "2026-03-03", "2026-04-03")
	body = strings.Replace(body, `Sport="Running"`, `Sport="Other"`, 1)
	body = strings.Replace(body, "4990", "2000", 1)
	body = strings.Replace(body, "</Activity>", "<Creator><Name>Strava</Name></Creator></Activity>", 1)
	call := func(method, path, tcx string) *httptest.ResponseRecorder {
		t.Helper()
		contentType, data := "", new(bytes.Buffer)
		if tcx != "" {
			contentType, data = uploadForm(t, path, "mi-fitness.tcx", []byte(tcx), "")
		}
		r := httptest.NewRequest(method, adminOrigin+path, data)
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Origin", adminOrigin)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, r)
		return response
	}
	importTCX := func(tcx string) {
		t.Helper()
		response := call("POST", "/admin/api/import/xiaomi", tcx)
		if response.Code != http.StatusAccepted {
			t.Fatalf("import: %d %s", response.Code, response.Body)
		}
		eventually(t, func() bool {
			status := call("GET", response.Header().Get("Location"), "").Body.String()
			return strings.Contains(status, `"state":"complete"`)
		})
	}

	auto, err := parseTCX(original{Name: "unlabeled.tcx", Data: []byte(body)}, "xiaomi")
	if err != nil || auto.Workouts[0].Item.Kind != "workout" || auto.Workouts[0].Item.DeviceName != "" {
		t.Fatalf("unlabeled Xiaomi TCX: %+v, %v", auto, err)
	}
	importTCX(body)
	enriched := strings.Replace(body, "<Creator>", "<Notes>Source: Mi Fitness cloud; sport type=2\nDevice: Example watch</Notes><Creator>", 1)
	mismatch := call("POST", "/admin/api/import/zepp/preview", enriched)
	if !strings.Contains(mismatch.Body.String(), "different import source") {
		t.Fatalf("cross-source selection was not rejected: %s", mismatch.Body)
	}
	invalid := call("POST", "/admin/api/import/unsupported/preview", enriched)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("unknown source was accepted: %s", invalid.Body)
	}
	enrichedID := archiveName(original{Type: "tcx", Data: []byte(enriched)}).ID
	if retired {
		db, closeDB, err := openPostgres(t.Context(), c.DatabaseURL)
		if err != nil {
			t.Fatal(err)
		}
		defer closeDB()
		// Model an older, correctly typed original that is no longer linked.
		if err := db.Create(&relayOriginalReplay{ID: enrichedID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	preview := call("POST", "/admin/api/import/xiaomi/preview", enriched)
	if !strings.Contains(preview.Body.String(), `"metadataUpdate":true`) {
		t.Fatalf("expected an update for the original source entry: %s", preview.Body)
	}
	importTCX(enriched)

	// A later export can omit the sport code even if its bytes are new.
	sparse := strings.Replace(body, "<Creator>", "<Notes>Exported workout</Notes><Creator>", 1)
	sparsePreview := call("POST", "/admin/api/import/xiaomi/preview", sparse)
	if sparsePreview.Code != http.StatusOK || !strings.Contains(sparsePreview.Body.String(), `"duplicate":true`) ||
		strings.Contains(sparsePreview.Body.String(), `"metadataUpdate":true`) {
		t.Errorf("a sparse import must not downgrade a typed workout: %d %s", sparsePreview.Code, sparsePreview.Body)
	}
	importTCX(sparse)

	var listing listedActivityPage
	xiaomi := call("GET", "/admin/api/activities?source=xiaomi", "")
	if xiaomi.Code != 200 || json.Unmarshal(xiaomi.Body.Bytes(), &listing) != nil || listing.Total != 1 ||
		listing.Items[0].ID != auto.Workouts[0].Item.ID || listing.Items[0].Kind != "walk" ||
		!strings.Contains(xiaomi.Body.String(), `"type":"xiaomi"`) ||
		!strings.Contains(xiaomi.Body.String(), enrichedID) {
		t.Fatalf("Xiaomi activity list: %d %s", xiaomi.Code, xiaomi.Body)
	}
	var feed blogFeed
	if err := json.Unmarshal(export(t, h), &feed); err != nil || len(feed.Activities) != 2 {
		t.Fatalf("expected the 2 km Xiaomi walk in the feed: %+v, %v", feed, err)
	}
	activity := feed.Activities[0]
	if activity.Source != "xiaomi" || activity.DeviceName != "Example watch" ||
		activity.DistanceKM != 2 || activity.Kind != "walk" || len(activity.Route) != 2 {
		t.Fatalf("unexpected Xiaomi activity: %+v", activity)
	}
}

func TestXiaomiTCXSportAndDeviceMetadata(t *testing.T) {
	for _, test := range []struct {
		code, sport, creator, kind, device string
	}{
		{"1", "Other", "Example running watch", "run", "Example running watch"},
		{"4", "Other", "", "hike", ""},
		{"", "Biking", "Strava with barometer", "ride", ""},
		{"3", "Running", "", "treadmill", ""},
		{"5", "Running", "", "run", ""},
		{"6", "Biking", "", "ride", ""},
		{"7", "Biking", "", "workout", ""},
		{"9", "Other", "", "swim", ""},
		{"11", "Other", "", "elliptical", ""},
		{"12", "Other", "", "yoga", ""},
		{"15", "Other", "", "hike", ""},
		{"301", "Other", "", "stair", ""},
		{"308", "Other", "", "strength", ""},
		{"333", "Other", "", "indoor_walk", ""},
	} {
		body := strings.Replace(sampleTCX, `Sport="Running"`, `Sport="`+test.sport+`"`, 1)
		body = strings.Replace(body, "</Activity>", "<Notes>Source: Mi Fitness cloud; sport type="+test.code+"</Notes><Creator><Name>"+test.creator+"</Name></Creator></Activity>", 1)
		file, err := parseTCX(original{Name: "xiaomi.tcx", Data: []byte(body)}, "tcx")
		if err != nil || len(file.Workouts) != 1 {
			t.Fatalf("expected auto-detected Xiaomi TCX: %+v, %v", file, err)
		}
		item := file.Workouts[0].Item
		if item.Source != "xiaomi" || item.Kind != test.kind || item.DeviceName != test.device {
			t.Fatalf("sport %q: expected %s and device %q, got %+v", test.code, test.kind, test.device, item)
		}
	}
}
