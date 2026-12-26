package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const actionTestToken = "example-relay-mcp-key"

func checkMCPActionTools(t *testing.T, session *mcp.ClientSession, wantRace, wantBuild bool) {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	count := 3
	if wantRace {
		count++
	}
	if wantBuild {
		count++
	}
	if len(list.Tools) != count {
		t.Fatalf("got %d tools, want %d", len(list.Tools), count)
	}
	found := make(map[string]bool)
	for _, tool := range list.Tools {
		switch tool.Name {
		case "trigger_blog_build", "update_activity_race":
			found[tool.Name] = true
			race := tool.Name == "update_activity_race"
			hint := tool.Annotations
			if hint == nil || hint.ReadOnlyHint || hint.DestructiveHint == nil || !*hint.DestructiveHint ||
				hint.IdempotentHint != race || hint.OpenWorldHint == nil || *hint.OpenWorldHint == race {
				t.Fatalf("inaccurate annotations for %s: %+v", tool.Name, hint)
			}
		}
	}
	if found["update_activity_race"] != wantRace || found["trigger_blog_build"] != wantBuild {
		t.Fatalf("unexpected admin tools: %v", found)
	}
}

func checkMCPActionError(t *testing.T, session *mcp.ClientSession, tool string, args any, contains string) {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil || !result.IsError {
		t.Fatalf("expected %s to fail: %v (%v)", tool, result, err)
	}
	for _, content := range result.Content {
		if message, ok := content.(*mcp.TextContent); ok && strings.Contains(message.Text, contains) {
			return
		}
	}
	t.Fatalf("%s did not return %q: %v", tool, contains, result.Content)
}

func concurrentActions(t *testing.T, session *mcp.ClientSession, tool string, arguments ...map[string]any) []map[string]any {
	t.Helper()
	results := make([]map[string]any, len(arguments))
	start := make(chan struct{})
	var group sync.WaitGroup
	for idx, args := range arguments {
		group.Go(func() {
			<-start
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil || result.IsError {
				t.Errorf("%s failed: %+v (%v)", tool, result, err)
				return
			}
			output, ok := result.StructuredContent.(map[string]any)
			if !ok {
				t.Errorf("%s did not return a structured object", tool)
				return
			}
			results[idx] = output
		})
	}
	close(start)
	group.Wait()
	return results
}

func TestManagedMCPRaceUpdate(t *testing.T) {
	cfg, management, _ := managedForTest(t)
	management.MCPBearerToken = actionTestToken
	management.MCPAdminActionsEnabled = true
	h, closeDB, err := newManagedTest(t.Context(), cfg, management, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)

	const id = "smoke-run-001"
	const link = "https://example.com/race"
	const nextLink = "https://example.com/new-race"
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"update_activity_race","arguments":{"activity_id":"smoke-run-001","race_name":"Unauthorized Race"}}}`
	for _, input := range []struct {
		headers []string
		origin  string
		code    int
	}{
		{nil, "", http.StatusUnauthorized},
		{[]string{"Bearer wrong-key"}, "", http.StatusUnauthorized},
		{[]string{"Bearer " + cfg.IngestToken}, "", http.StatusUnauthorized},
		{[]string{"Bearer " + cfg.ReadToken}, "", http.StatusUnauthorized},
		{[]string{"Bearer " + actionTestToken, "Bearer wrong-key"}, "", http.StatusUnauthorized},
		{[]string{"Bearer " + actionTestToken}, "https://browser.example", http.StatusForbidden},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Origin", input.origin)
		for _, header := range input.headers {
			r.Header.Add("Authorization", header)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != input.code {
			t.Fatalf("unauthorized MCP call returned %d, want %d", w.Code, input.code)
		}
	}
	if feed := export(t, h); bytes.Contains(feed, []byte(`"race":`)) {
		t.Fatal("an unauthorized MCP call edited a race")
	}

	session := trainingClient(t, h, actionTestToken)
	checkMCPActionTools(t, session, true, false)
	for _, input := range []struct {
		args map[string]any
		msg  string
	}{
		{map[string]any{"race_name": "Race"}, "activity_id"},
		{map[string]any{"activity_id": id, "race_name": nil, "race_link": nil}, "supply race_name"},
		{map[string]any{"activity_id": " ", "race_name": "Race"}, "valid activity_id"},
		{map[string]any{"activity_id": strings.Repeat("a", 1025), "race_name": "Race"}, "valid activity_id"},
		{map[string]any{"activity_id": "missing", "race_name": "Race"}, "activity not found"},
		{map[string]any{"activity_id": id, "race_link": link}, "enter a race name"},
		{map[string]any{"activity_id": id, "race_name": "Race", "race_link": "/race"}, "HTTP or HTTPS"},
		{map[string]any{"activity_id": id, "race_name": "A\nB"}, "one line"},
		{map[string]any{"activity_id": id, "race_name": "Race", "hidden": true}, "hidden"},
		{map[string]any{"activity_id": id, "race_name": 42}, "race_name"},
	} {
		checkMCPActionError(t, session, "update_activity_race", input.args, input.msg)
	}
	update := func(args map[string]any, want activityRace) {
		t.Helper()
		args["activity_id"] = id
		got := callTraining[raceUpdateResult](t, session, "update_activity_race", args)
		if got.ActivityID != id || got.Race != want {
			t.Fatalf("unexpected race result: %+v, want %+v", got, want)
		}
	}
	update(map[string]any{"race_name": "  Sample Race  ", "race_link": link}, activityRace{Name: "Sample Race", URL: link})
	update(map[string]any{"race_name": nil, "race_link": nextLink}, activityRace{Name: "Sample Race", URL: nextLink})
	update(map[string]any{"race_name": "Next Race"}, activityRace{Name: "Next Race", URL: nextLink})
	checkMCPActionError(t, session, "update_activity_race", map[string]any{"activity_id": id, "race_name": ""}, "enter a race name")
	update(map[string]any{"race_link": " "}, activityRace{Name: "Next Race"})

	const parallelName = "Parallel Race"
	concurrentActions(t, session, "update_activity_race",
		map[string]any{"activity_id": id, "race_name": parallelName},
		map[string]any{"activity_id": id, "race_link": link},
	)
	before := export(t, h)
	if !bytes.Contains(before, []byte(parallelName)) || !bytes.Contains(before, []byte(link)) {
		t.Fatal("concurrent race edits did not both reach the feed")
	}
	update(map[string]any{"race_name": parallelName}, activityRace{Name: parallelName, URL: link})
	if !bytes.Equal(before, export(t, h)) {
		t.Fatal("same-value edit changed the published feed")
	}
	update(map[string]any{"race_name": "", "race_link": ""}, activityRace{})
	if feed := export(t, h); bytes.Contains(feed, []byte(`"race":`)) {
		t.Fatal("cleared race is still in the feed")
	}
}

func TestMCPBlogBuild(t *testing.T) {
	var mode, dispatches atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /actions/workflows/deploy.yml/runs":
			runs := `{"workflow_runs":[]}`
			if mode.Load() == 1 {
				runs = `{"workflow_runs":[{"id":42,"status":"queued"}]}`
			}
			if mode.Load() == 3 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, runs)
		case "POST /actions/workflows/deploy.yml/dispatches":
			dispatches.Add(1)
			if mode.Load() == 2 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.WriteString(w, `{"workflow_run_id":43}`)
		case "GET /actions/runs/43":
			value := `{"id":43,"status":"completed"}`
			if mode.Load() == 0 {
				value = `{"id":43,"status":"in_progress"}`
			}
			_, _ = io.WriteString(w, value)
		default:
			t.Errorf("unexpected fixture workflow request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	admin, err := newAdmin(postgresStore{}, ManagementConfig{
		Origin: adminOrigin, BlogRepository: testBlogRepo, BlogToken: testBlogToken,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	admin.blog.api = github.URL + "/actions/"
	mux := http.NewServeMux()
	admin.mount(mux)
	mountMCP(mux, mockTrainingRepository{}, logger, nil, actionTestToken, (mcpAdminActions{blog: admin.blog}).register)
	req := httptest.NewRequest(http.MethodPost, adminOrigin+"/admin/api/blog-deploy", nil)
	req.Header.Set("Origin", adminOrigin)
	req.Header.Set("Authorization", "Bearer "+actionTestToken)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("MCP key alone authorized the Web admin: %d", w.Code)
	}

	session := trainingClient(t, mux, actionTestToken)
	checkMCPActionTools(t, session, true, true)
	checkMCPActionError(t, session, "trigger_blog_build", map[string]string{"ref": "other"}, "ref")
	if dispatches.Load() != 0 {
		t.Fatal("an invalid request dispatched a build")
	}
	const runURL = "https://github.com/example/blog/actions/runs/43"
	statuses := make(map[any]int)
	for _, result := range concurrentActions(t, session, "trigger_blog_build", map[string]any{}, map[string]any{}) {
		if result["run_id"] != json.Number("43") || result["run_url"] != runURL {
			t.Fatalf("unexpected concurrent build result: %v", result)
		}
		statuses[result["status"]]++
	}
	if statuses["dispatched"] != 1 || statuses["already_active"] != 1 || dispatches.Load() != 1 {
		t.Fatalf("concurrent calls returned %v and dispatched %d times", statuses, dispatches.Load())
	}
	mode.Store(1)
	got := callTraining[blogBuildResult](t, session, "trigger_blog_build", struct{}{})
	if got.Status != "already_active" || got.RunID != 42 || got.RunURL != "https://github.com/example/blog/actions/runs/42" {
		t.Fatalf("did not return existing queued run: %+v", got)
	}

	mode.Store(2)
	for range 2 {
		got := callTraining[blogBuildResult](t, session, "trigger_blog_build", struct{}{})
		if got.Status != "unconfirmed" || got.RunID != 0 || got.RunURL != "" || got.Message == "" {
			t.Fatalf("uncertain build returned %+v", got)
		}
	}
	mode.Store(3)
	checkMCPActionError(t, session, "trigger_blog_build", struct{}{}, "could not check or start")
	if got := dispatches.Load(); got != 2 {
		t.Fatalf("received %d dispatches, want one confirmed and one unconfirmed", got)
	}
}

func TestMCPAdminActionsConfiguration(t *testing.T) {
	env := map[string]string{"MCP_ADMIN_ACTIONS_ENABLED": "true"}
	value := func(key string) string { return env[key] }
	if _, err := ManagementFromEnv(value); err == nil {
		t.Fatal("admin actions enabled without managed mode")
	}
	env["DATABASE_URL"] = "postgres://example"
	if _, err := ManagementFromEnv(value); err == nil {
		t.Fatal("admin actions enabled without a dedicated MCP key")
	}
	env["MCP_BEARER_TOKEN"] = actionTestToken
	if config, err := ManagementFromEnv(value); err != nil || !config.MCPAdminActionsEnabled {
		t.Fatalf("could not enable admin actions: %v", err)
	}
	env["MCP_ADMIN_ACTIONS_ENABLED"] = "invalid"
	if _, err := ManagementFromEnv(value); err == nil {
		t.Fatal("invalid admin actions configuration accepted")
	}

	mux := http.NewServeMux()
	mountMCP(mux, mockTrainingRepository{}, slog.Default(), nil, actionTestToken)
	checkMCPActionTools(t, trainingClient(t, mux, actionTestToken), false, false)
}
