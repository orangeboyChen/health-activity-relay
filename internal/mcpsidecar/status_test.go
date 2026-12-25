package mcpsidecar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGrantStatusFailsClosed(t *testing.T) {
	key := strings.Repeat("k", 32)
	id := strings.Repeat("a", 43)
	var condition atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Grant string `json:"grant_id"`
		}
		if r.Method != "POST" || r.URL.Path != "/_sidecar/grant-status" || r.Header.Get("Authorization") != "Bearer "+key ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body.Grant != id {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		active, principal, expires := true, "local:owner", time.Now().Add(time.Hour)
		switch condition.Load() {
		case 1:
			active = false
		case 2:
			principal = "local:other"
		case 3:
			expires = time.Now().Add(-time.Hour)
		case 4:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 5:
			w.Write([]byte(`{"unrelated":true}`))
			return
		case 6:
			http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": active, "principal": principal, "expires_at": expires})
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{"MCP_SIDECAR_UPSTREAM_TOKEN": strings.Repeat("a", 32), "MCP_SIDECAR_PRINCIPAL": "local:owner",
		"MCP_SIDECAR_GRANT_STATUS_URL": srv.URL + "/_sidecar/grant-status", "MCP_SIDECAR_GRANT_STATUS_TOKEN": key}
	read := func(k string) string { return env[k] }
	cfg, err := FromEnv(read)
	if err != nil {
		t.Fatal(err)
	}
	status, err := cfg.Status(read)
	if err != nil || !strings.HasPrefix(status.Owner(), "sidecar:") {
		t.Fatalf("status: %v", err)
	}
	for i := int32(0); i <= 6; i++ {
		condition.Store(i)
		active, err := status.Active(t.Context(), id)
		if active != (i == 0) || (err != nil) != (i >= 4) {
			t.Fatalf("condition %d: active=%t error=%v", i, active, err)
		}
	}
	if active, err := status.Active(t.Context(), "invalid"); active || err != nil {
		t.Fatalf("malformed ID: active=%t error=%v", active, err)
	}
	env["MCP_SIDECAR_GRANT_STATUS_TOKEN"] = env["MCP_SIDECAR_UPSTREAM_TOKEN"]
	if _, err := cfg.Status(read); err == nil {
		t.Fatal("bridge and status tokens must differ")
	}
}
