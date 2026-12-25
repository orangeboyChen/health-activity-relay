package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orangeboyChen/health-activity-relay/internal/mcpoauth"
)

func TestSidecarWorkoutDeliveryChecksLiveGrant(t *testing.T) {
	dsn := databaseForTest(t)
	cfg := testConfig(t)
	const (
		proxyKey  = "synthetic-proxy-fixture-key-00000000"
		statusKey = "synthetic-status-fixture-key-0000000"
		apiKey    = "app-key-fixture"
	)
	grant := strings.Repeat("a", 43)
	var availability atomic.Int32
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID string `json:"grant_id"`
		}
		if r.Header.Get("Authorization") != "Bearer "+statusKey || json.NewDecoder(r.Body).Decode(&msg) != nil || msg.ID != grant {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if availability.Load() == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": availability.Load() == 0, "principal": "local:owner", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer status.Close()
	env := map[string]string{
		"DATABASE_URL": dsn, "MCP_EVENTS_ENABLED": "true", "MCP_BEARER_TOKEN": apiKey,
		"MCP_SIDECAR_UPSTREAM_TOKEN": proxyKey, "MCP_SIDECAR_PRINCIPAL": "local:owner",
		"MCP_SIDECAR_GRANT_STATUS_URL": status.URL + "/_sidecar/grant-status", "MCP_SIDECAR_GRANT_STATUS_TOKEN": statusKey,
		"S3_ENDPOINT": "http://127.0.0.1:9000", "S3_BUCKET": "workout-fixture", "S3_ACCESS_KEY": "test-fixture", "S3_SECRET_KEY": "test-fixture-secret",
		"ADMIN_ORIGIN": adminOrigin,
	}
	c, err := ManagementFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	h, closeManaged, err := newManagedTest(t.Context(), cfg, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer closeManaged()
	rpc := func(method, params, proxy, principal, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		if principal != "" {
			req.Header.Set("Mcp-Auth-Principal", principal)
			req.Header.Set("Mcp-Auth-Grant-Id", grant)
		}
		if proxy != "" {
			req.Header.Set("Mcp-Auth-Upstream-Token", proxy)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if r := rpc("events/list", `{}`, "", "local:owner", ""); r.Code != 401 {
		t.Fatalf("spoofed identity: %d", r.Code)
	}
	if r := rpc("events/list", `{}`, proxyKey, "local:owner", ""); r.Code != 200 || !strings.Contains(r.Body.String(), "workout.created") {
		t.Fatalf("events/list: %d %s", r.Code, r.Body)
	}
	if r := rpc("server/discover", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`, "", "", apiKey); r.Code != 200 || strings.Contains(r.Body.String(), `"events":{}`) {
		t.Fatalf("key discovery: %d %s", r.Code, r.Body)
	}
	db, closeDB, err := openPostgresWithNativeOAuth(t.Context(), dsn, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if db.Migrator().HasTable(&mcpoauth.Grant{}) {
		t.Fatal("unexpected native grant table")
	}
	var verified, delivered int
	e := workoutEvents{db: db, binding: c.MCPSidecarStatus.Owner(), grantCheck: c.MCPSidecarStatus.Active, logger: slog.Default(),
		client: &http.Client{Transport: workoutRoundTrip(func(r *http.Request) (*http.Response, error) {
			var fields map[string]json.RawMessage
			if json.NewDecoder(r.Body).Decode(&fields) != nil || r.Header.Get("webhook-signature") == "" {
				t.Fatal("missing signed event")
			}
			if len(fields["challenge"]) != 0 {
				verified++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"challenge":%s}`, fields["challenge"])))}, nil
			}
			delivered++
			return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
		})}}
	secret := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	sub := json.RawMessage(fmt.Sprintf(`{"name":"workout.created","arguments":{},"delivery":{"mode":"webhook","url":"https://events.example.test/hook","secret":%q}}`, secret))
	if _, code, detail := e.request(t.Context(), grant, "events/subscribe", sub); code != 0 || verified != 1 {
		t.Fatalf("subscribe: %d %s", code, detail)
	}
	store := postgresStore{db: db, archive: workoutTestArchive{files: map[string][]byte{}}, events: &e}
	ingest := func(id string, stamp time.Time) {
		t.Helper()
		body := fmt.Sprintf(`{"data":{"workouts":[{"id":%q,"name":"Running","start":%q,"duration":1200,"distance":{"qty":3,"units":"km"}}]}}`, id, stamp.UTC().Format(time.RFC3339))
		if err := store.ingestBody(t.Context(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	ingest("sidecar-queued", now)
	run := func() {
		t.Helper()
		if ok, err := e.deliver(t.Context()); !ok || err != nil {
			t.Fatalf("delivery: %t %v", ok, err)
		}
	}
	availability.Store(1)
	run()
	if delivered != 0 {
		t.Fatal("status outage allowed a callback")
	}
	if err := db.Model(&workoutDelivery{}).Where("activity_id = ?", "sidecar-queued").Update("next_attempt", now.Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	availability.Store(0)
	run()
	if delivered != 1 {
		t.Fatal("queued event did not retry")
	}
	ingest("sidecar-revoked", now.Add(-time.Minute))
	availability.Store(2)
	run()
	if delivered != 1 {
		t.Fatal("revoked grant allowed delivery")
	}
}
