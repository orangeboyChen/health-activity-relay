package relay

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type listedActivityPage struct {
	Page  int      `json:"page"`
	Pages int      `json:"pages"`
	Limit int      `json:"limit"`
	Total int      `json:"total"`
	Kinds []string `json:"kinds"`
	Years []int    `json:"years"`
	Zone  string   `json:"timeZone"`
	Items []struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Hidden   bool   `json:"hidden"`
		HasRoute bool   `json:"hasRoute"`
	} `json:"items"`
}

func TestManagedActivityPagesAndFilters(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.ActivityZone, c.OpenSetup, c.ImportLegacy = "Asia/Shanghai", true, false
	h, cleanup, err := newManagedTest(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	history := `{"workouts":[
	{"id":"old","name":"Running","start":"2025-12-31T15:59:59Z","duration":1200,"distance":{"qty":5,"units":"km"}},
	{"id":"new-b","name":"Running","start":"2025-12-31T16:00:00Z","duration":1200,"distance":{"qty":5,"units":"km"}},
	{"id":"new-a","name":"Running","start":"2025-12-31T16:00:00.001Z","duration":1200,"distance":{"qty":5,"units":"km"}},
	{"id":"other","name":"Yoga","start":"2026-01-01T10:00:00Z","duration":2400}
	]}`
	if actual := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(history)); actual.Code != 204 {
		t.Fatalf("ingest: %d %s", actual.Code, actual.Body)
	}
	send := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, adminOrigin+"/admin/api/activities"+path, nil)
		r.Header.Set("Origin", adminOrigin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	list := func(query string) listedActivityPage {
		t.Helper()
		response := send("GET", query)
		var result listedActivityPage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
			bytes.Contains(response.Body.Bytes(), []byte(`"route"`)) {
			t.Fatalf("bad result: %d %s", response.Code, response.Body)
		}
		return result
	}
	all := list("")
	if all.Total != 5 || all.Page != 1 || all.Limit != 25 || all.Zone != "Asia/Shanghai" ||
		!reflect.DeepEqual(all.Years, []int{2026, 2025}) || !reflect.DeepEqual(all.Kinds, []string{"run", "yoga"}) {
		t.Fatalf("unexpected facets and limits: %+v", all)
	}
	one := list("?kind=run&year=2026&limit=1&page=2")
	if one.Total != 3 || one.Pages != 3 || one.Page != 2 || len(one.Items) != 1 || one.Items[0].ID != "new-a" {
		t.Fatalf("wrong page or tie-break order: %+v", one)
	}
	older := list("?year=2025")
	if older.Total != 1 || older.Items[0].ID != "old" {
		t.Fatalf("wrong year boundary: %+v", older)
	}
	last := list("?kind=run&year=2026&limit=1&page=50")
	if last.Page != 3 || len(last.Items) != 1 || last.Items[0].ID != "new-b" {
		t.Fatalf("out-of-range page: %+v", last)
	}
	if response := send("DELETE", "/new-a"); response.Code != 204 {
		t.Fatalf("delete: %d %s", response.Code, response.Body)
	}
	deleted := list("?status=deleted&kind=run&year=2026")
	if deleted.Total != 1 || deleted.Items[0].ID != "new-a" {
		t.Fatalf("wrong deleted selection: %+v", deleted)
	}
	if all := list("?status=all&kind=run"); all.Total != 4 {
		t.Fatalf("all states: %+v", all)
	}
	empty := list("?kind=swim&limit=1&page=2")
	if empty.Total != 0 || empty.Page != 1 || empty.Pages != 1 || len(empty.Items) != 0 {
		t.Fatalf("empty page: %+v", empty)
	}
	yoga := list("?kind=yoga")
	if yoga.Total != 1 || yoga.Items[0].ID != "other" || yoga.Items[0].HasRoute {
		t.Fatalf("activity without GPS advertised a route: %+v", yoga)
	}
	if response := send("GET", "/other/route"); response.Code != 404 {
		t.Fatalf("activity without GPS route returned %d: %s", response.Code, response.Body)
	}
	for _, filter := range []string{"?limit=101", "?page=0", "?year=old", "?status=invalid"} {
		if resp := send("GET", filter); resp.Code != 400 {
			t.Errorf("%s: expected 400, got %d", filter, resp.Code)
		}
	}
	c.ActivityZone = "Invalid/Zone"
	if _, closeInvalid, err := newManagedTest(t.Context(), config, c, slog.Default()); err == nil {
		closeInvalid()
		t.Fatal("invalid time zone was accepted")
	}
}

func TestExplicitPasskeySettings(t *testing.T) {
	c := ManagementConfig{Origin: "https://activities.example.co.uk", RPID: "example.co.uk", RPDisplayName: "Training log"}
	engine, err := newPasskeys(nil, c)
	if err != nil || engine.engine.Config.RPID != "example.co.uk" || engine.engine.Config.RPDisplayName != "Training log" ||
		!reflect.DeepEqual(engine.engine.Config.RPOrigins, []string{c.Origin}) {
		t.Fatalf("Passkey config %+v, %v", engine, err)
	}
	for _, id := range []string{"co.uk", "example.org", "https://example.co.uk", "example.co.uk:443"} {
		c.RPID = id
		if _, err := newPasskeys(nil, c); err == nil {
			t.Fatalf("invalid RP ID %q accepted", id)
		}
	}
	env := map[string]string{"DATABASE_URL": "postgres://example", "ACTIVITY_TIME_ZONE": "Asia/Shanghai", "WEBAUTHN_RP_ID": "example.co.uk", "WEBAUTHN_RP_DISPLAY_NAME": "Training log"}
	settings, err := ManagementFromEnv(func(key string) string { return env[key] })
	if err != nil || settings.RPID != "example.co.uk" || settings.RPDisplayName != "Training log" || settings.ActivityZone != "Asia/Shanghai" {
		t.Fatalf("environment settings %+v, %v", settings, err)
	}
}
