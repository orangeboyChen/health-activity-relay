package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func request(handler http.Handler, method, path, token, contentType string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func readFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("../../testdata/workouts.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func testConfig(t *testing.T) Config {
	return Config{DataDir: t.TempDir(), IngestToken: "writer", ReadToken: "reader", MaxBodyBytes: 4096}
}

func testHandler(t *testing.T, config Config) http.Handler {
	t.Helper()
	handler, err := New(config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func export(t *testing.T, handler http.Handler) []byte {
	t.Helper()
	response := request(handler, "GET", "/activities.json", "reader", "", nil)
	if response.Code != 200 || response.Header().Get("Content-Type") != "application/json" ||
		response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected feed response: %d %v", response.Code, response.Header())
	}
	return response.Body.Bytes()
}

func TestIngestExportAndRestart(t *testing.T) {
	config := testConfig(t)
	handler := testHandler(t, config)
	if empty := string(export(t, handler)); empty != `{"updatedAt":null,"activities":[]}` {
		t.Fatalf("unexpected initial feed: %s", empty)
	}
	body := readFixture(t)
	upload := func(body []byte) {
		t.Helper()
		response := request(handler, "POST", "/ingest", "writer", "application/json; charset=utf-8", bytes.NewReader(body))
		if response.Code != 204 {
			t.Fatalf("unexpected ingest response: %d %s", response.Code, response.Body)
		}
	}

	upload(body)
	initial := export(t, handler)
	var feed activityFeed
	if err := json.Unmarshal(initial, &feed); err != nil {
		t.Fatal(err)
	}
	if feed.UpdatedAt == nil || len(feed.Activities) != 1 {
		t.Fatalf("invalid feed: %s", initial)
	}
	item := feed.Activities[0]
	if item.ID != "smoke-run-001" || item.Date.Format("2006-01-02 15:04") != "2026-03-03 23:00" ||
		item.DurationMinutes != 30 || len(item.Route) != 2 || item.Route[0] != (point{114.061, 22.551}) {
		t.Fatalf("incorrect normalization: %+v", item)
	}

	upload(body)
	// A bytewise different export with identical content is archived but
	// does not change the published feed.
	upload(append([]byte(" \n"), body...))
	upload([]byte(`{"workouts":[]}`))
	if actual := export(t, handler); !bytes.Equal(actual, initial) {
		t.Fatalf("duplicate uploads changed the feed: %s", actual)
	}

	updated := []byte(`{"workouts":[{"id":"smoke-run-001","name":"Running","start":"2026-03-03T23:00:00Z","duration":1740,"distance":{"qty":5,"units":"km"}}]}`)
	upload(updated)
	before := export(t, handler)
	if err := json.Unmarshal(before, &feed); err != nil {
		t.Fatal(err)
	}
	if len(feed.Activities) != 1 || feed.Activities[0].DurationMinutes != 29 || len(feed.Activities[0].Route) != 2 {
		t.Fatalf("updated workout did not preserve its GPS route: %s", before)
	}
	if city := feed.Activities[0].City; city == nil || city.Name != "深圳" {
		t.Fatalf("updated workout lost the city of the retained GPS route: %s", before)
	}
	handler = testHandler(t, config)
	if actual := export(t, handler); !bytes.Equal(actual, before) {
		t.Fatalf("recovered feed differs after restart: %s", actual)
	}
	upload(updated)
	entries, err := os.ReadDir(filepath.Join(config.DataDir, "uploads"))
	if err != nil || len(entries) != 4 {
		t.Fatalf("expected four unique archived uploads, got %d (%v)", len(entries), err)
	}
	recoveredRaw, err := os.ReadFile(filepath.Join(config.DataDir, "uploads", entries[0].Name()))
	if err != nil || !bytes.Equal(recoveredRaw, body) {
		t.Fatalf("raw upload did not survive exactly: %v", err)
	}
}

func TestHTTPContract(t *testing.T) {
	config := testConfig(t)
	config.MaxBodyBytes = 64
	handler := testHandler(t, config)
	cases := []struct {
		name, method, path, token, contentType, body string
		status                                       int
	}{
		{"health", "GET", "/healthz", "", "", "", 204},
		{"missing", "GET", "/unknown", "", "", "", 404},
		{"wrong method", "GET", "/ingest", "", "", "", 405},
		{"missing token", "GET", "/activities.json", "", "", "", 401},
		{"write token cannot export", "GET", "/activities.json", "writer", "", "", 401},
		{"read token cannot ingest", "POST", "/ingest", "reader", "application/json", "", 401},
		{"wrong type", "POST", "/ingest", "writer", "text/plain", "{}", 415},
		{"missing type", "POST", "/ingest", "writer", "", "{}", 415},
		{"too large", "POST", "/ingest", "writer", "application/json", strings.Repeat("x", 65), 413},
		{"broken JSON", "POST", "/ingest", "writer", "application/json", `{"workouts":[`, 400},
		{"wrong format", "POST", "/ingest", "writer", "application/json", `{"data":{"metrics":[]}}`, 400},
		{"empty export", "POST", "/ingest", "writer", "application/json", `{"data":{"workouts":[]}}`, 204},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := request(handler, tc.method, tc.path, tc.token, tc.contentType, strings.NewReader(tc.body))
			if result.Code != tc.status {
				t.Fatalf("got %d, want %d (%s)", result.Code, tc.status, result.Body)
			}
			if tc.status == 401 && (result.Header().Get("WWW-Authenticate") != "Bearer" ||
				result.Header().Get("Cache-Control") != "no-store") {
				t.Fatalf("invalid authentication challenge: %v", result.Header())
			}
		})
	}
	handler.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest("HEAD", "/healthz", nil),
	)
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("disconnected") }

func TestIngestFailuresLeaveSnapshotAvailable(t *testing.T) {
	config := testConfig(t)
	handler := testHandler(t, config)
	initial := export(t, handler)
	resp := request(handler, "POST", "/ingest", "writer", "application/json", brokenReader{})
	if resp.Code != 400 {
		t.Fatalf("failed body read returned %d", resp.Code)
	}
	journal := filepath.Join(config.DataDir, "uploads")
	backup := journal + "-offline"
	if err := os.Rename(journal, backup); err != nil {
		t.Fatal(err)
	}
	body := readFixture(t)
	resp = request(handler, "POST", "/ingest", "writer", "application/json", bytes.NewReader(body))
	if resp.Code != 503 || !bytes.Equal(initial, export(t, handler)) {
		t.Fatalf("storage failure mutated feed or returned the wrong status: %d", resp.Code)
	}
	if err := os.Rename(backup, journal); err != nil {
		t.Fatal(err)
	}
	resp = request(handler, "POST", "/ingest", "writer", "application/json", bytes.NewReader(body))
	if resp.Code != 204 || bytes.Equal(initial, export(t, handler)) {
		t.Fatalf("retry did not update the feed: %d", resp.Code)
	}
}

func TestConcurrentUploadsAndReads(t *testing.T) {
	handler := testHandler(t, testConfig(t))
	body := readFixture(t)
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			resp := request(handler, "POST", "/ingest", "writer", "application/json", bytes.NewReader(body))
			if resp.Code != 204 {
				t.Errorf("upload returned %d", resp.Code)
			}
		})
		group.Go(func() {
			resp := request(handler, "GET", "/activities.json", "reader", "", nil)
			if resp.Code != 200 || !json.Valid(resp.Body.Bytes()) {
				t.Errorf("read returned an invalid snapshot: %d %q", resp.Code, resp.Body)
			}
		})
	}
	group.Wait()
	var feed activityFeed
	if err := json.Unmarshal(export(t, handler), &feed); err != nil || len(feed.Activities) != 1 {
		t.Fatalf("expected one activity after concurrent duplicate uploads: %v %+v", err, feed)
	}
}

func TestOpenRejectsInvalidConfiguration(t *testing.T) {
	cases := []Config{
		{},
		{DataDir: t.TempDir(), MaxBodyBytes: 1, IngestToken: "same", ReadToken: "same"},
		{DataDir: t.TempDir(), MaxBodyBytes: 1, IngestToken: "bad token", ReadToken: "read"},
	}
	for _, config := range cases {
		if _, err := New(config, slog.Default()); err == nil {
			t.Fatalf("accepted invalid configuration: %+v", config)
		}
	}
	config := testConfig(t)
	config.DataDir = filepath.Join(config.DataDir, "file")
	if err := os.WriteFile(config.DataDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(config, slog.Default()); err == nil {
		t.Fatal("accepted a file as the data directory")
	}
}
