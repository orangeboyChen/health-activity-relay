package relay

import (
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateActivityRace(t *testing.T) {
	for _, test := range []struct {
		name, link string
		valid      bool
	}{
		{"", "", true},
		{"  海湾马拉松 ", " https://example.com/race ", true},
		{"Local Race", "", true},
		{"Local Race", "http://example.com:8080/race", true},
		{" ", "https://example.com/race", false},
		{"Example\nRace", "", false},
		{"Example\x00Race", "", false},
		{strings.Repeat("跑", 161), "", false},
		{"Race", strings.Repeat("a", 2049), false},
		{"Race", "/race", false},
		{"Race", "//example.com/race", false},
		{"Race", "javascript:alert(1)", false},
		{"Race", "https:/example.com/race", false},
		{"Race", "https://user:secret@example.com/race", false},
		{"Race", "https://[broken", false},
	} {
		item, err := (activityRace{Name: test.name, URL: test.link}).validated()
		if (err == nil) != test.valid {
			t.Errorf("validate %q and %q: %v", test.name, test.link, err)
		}
		if test.valid && (item.Name != strings.TrimSpace(test.name) || item.URL != strings.TrimSpace(test.link)) {
			t.Errorf("invalid normalization: %+v", item)
		}
	}
}

func TestManagedRaceMetadataSurvivesReimportAndRespectsVisibility(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.ImportLegacy = true, false
	h, cleanup, err := newManagedTest(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	runID := "smoke-run-001"
	workout := string(readFixture(t))
	ingest := func(body string) {
		t.Helper()
		result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(body))
		if result.Code != 204 {
			t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
		}
	}
	ingest(strings.Replace(workout, `"id": "smoke-run-001",`, `"id": "smoke-run-001", "race":{"name":"Imported race"},`, 1))
	ingest(`{"workouts":[{"id":"no-gps","name":"Swimming","start":"2026-03-05T07:00:00Z","duration":1800}]}`)

	admin := func(method, path, body string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, adminOrigin+"/admin/api/activities"+path, strings.NewReader(body))
		req.Header.Set("Origin", adminOrigin)
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res.Body.Bytes()
	}
	find := func(id string) (blogActivity, bool) {
		t.Helper()
		var feed blogFeed
		if err := json.Unmarshal(export(t, h), &feed); err != nil {
			t.Fatal(err)
		}
		publicID := blogActivityID([]byte(config.IngestToken), id)
		for _, item := range feed.Activities {
			if item.ID == publicID {
				return item, true
			}
		}
		return blogActivity{}, false
	}
	details := func(path string) map[string]json.RawMessage {
		t.Helper()
		var detail struct {
			Activity map[string]json.RawMessage `json:"activity"`
		}
		if err := json.Unmarshal(admin("GET", path, "", 200), &detail); err != nil {
			t.Fatal(err)
		}
		return detail.Activity
	}

	if item, exists := find(runID); !exists || item.Race != nil {
		t.Fatalf("imported race leaked into the feed: %+v %v", item, exists)
	}
	racePath := "/" + runID + "/race"
	admin("PUT", racePath, `{"url":"https://example.com/race"}`, 400)
	admin("PUT", racePath, `{"name":"Race","url":"javascript:alert(1)"}`, 400)
	admin("PUT", "/missing/race", `{"name":"Race"}`, 404)
	admin("PUT", racePath, `{"name":"  海湾马拉松  ","url":" https://example.com/race "}`, 204)
	wantRace := activityRace{Name: "海湾马拉松", URL: "https://example.com/race"}
	assertRace := func(path string) {
		t.Helper()
		var got activityRace
		if err := json.Unmarshal(details(path)["race"], &got); err != nil || got != wantRace {
			t.Fatalf("incorrect admin race at %s: %+v %v", path, got, err)
		}
	}
	assertRace("/" + runID)
	assertRace("/" + runID + "/route")
	if body := string(admin("GET", "?kind=run", "", 200)); !strings.Contains(body, wantRace.Name) {
		t.Fatalf("admin list missing race: %s", body)
	}

	ingest(strings.Replace(workout, "1800", "1740", 1))
	if item, exists := find(runID); !exists || item.Race == nil || *item.Race != wantRace || item.DurationMinutes != 29 {
		t.Fatalf("race did not survive the replacement import: %+v %v", item, exists)
	}

	admin("POST", "/"+runID+"/hide", "", 204)
	admin("PUT", racePath, `{"name":"Renamed Race"}`, 204)
	if item, exists := find(runID); exists {
		t.Fatalf("hidden activity was published: %+v", item)
	}
	admin("POST", "/"+runID+"/show", "", 204)
	if item, exists := find(runID); !exists || item.Race == nil || *item.Race != (activityRace{Name: "Renamed Race"}) {
		t.Fatalf("name-only race did not publish: %+v %v", item, exists)
	}
	admin("PUT", racePath, `{"name":""}`, 204)
	if item, exists := find(runID); !exists || item.Race != nil {
		t.Fatalf("cleared race is still published: %+v %v", item, exists)
	}
	if _, present := details("/" + runID)["race"]; present {
		t.Fatal("cleared race is still present in admin details")
	}
	admin("PUT", "/no-gps/race", `{"name":"Example Swim"}`, 204)
	admin("GET", "/no-gps/route", "", 404)
	item := details("/no-gps")
	if _, present := item["route"]; present || string(item["race"]) != `{"name":"Example Swim"}` {
		t.Fatalf("unexpected details for GPS-free activity: %+v", item)
	}
	if item, exists := find("no-gps"); !exists || item.Race == nil || item.Race.Name != "Example Swim" {
		t.Fatalf("GPS-free activity race did not publish: %+v %v", item, exists)
	}
}
