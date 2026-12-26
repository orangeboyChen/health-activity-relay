package relay

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const actionTestToken = "example-relay-mcp-key"

func actionTestBrowser(t *testing.T, h http.Handler, method, target, origin string, session *http.Cookie, code int, contains string) {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	r.Header.Set("Origin", origin)
	if session != nil {
		r.AddCookie(session)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != code || !strings.Contains(w.Body.String(), contains) {
		t.Fatalf("%s returned %d, want %d and %q: %s", method, w.Code, code, contains, w.Body)
	}
}

func actionTestError(t *testing.T, session *mcp.ClientSession, tool string, args any, contains string) {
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

func checkRelayTools(t *testing.T, session *mcp.ClientSession, want map[string]bool) {
	t.Helper()
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]bool)
	for _, tool := range list.Tools {
		switch tool.Name {
		case "trigger_blog_build", "update_activity_race", "get_relay_action":
			found[tool.Name] = true
			if readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint; readOnly != (tool.Name == "get_relay_action") {
				t.Fatalf("unexpected read-only hint for %s", tool.Name)
			}
		}
	}
	for _, name := range []string{"trigger_blog_build", "update_activity_race", "get_relay_action"} {
		if found[name] != want[name] {
			t.Fatalf("%s availability = %t, want %t", name, found[name], want[name])
		}
	}
}

func TestManagedMCPRaceApproval(t *testing.T) {
	cfg, management, _ := managedForTest(t)
	management.MCPBearerToken = actionTestToken
	management.MCPAdminActionsEnabled = true
	h, closeDB, err := newManagedTest(t.Context(), cfg, management, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)

	session := trainingClient(t, h, actionTestToken)
	checkRelayTools(t, session, map[string]bool{"update_activity_race": true, "get_relay_action": true})
	const id = "smoke-run-001"
	const link = "https://example.com/race"
	const nextLink = "https://example.com/new-race"
	race := func(args map[string]any) relayActionResult {
		t.Helper()
		args["activity_id"] = id
		result := callTraining[relayActionResult](t, session, "update_activity_race", args)
		target, err := url.Parse(result.ApprovalURL)
		if err != nil || result.Status != "awaiting_approval" || result.ActivityID != id ||
			target.Scheme+"://"+target.Host != adminOrigin || target.Path != relayActionPath+result.RequestID {
			t.Fatalf("invalid pending race edit: %+v (%v)", result, err)
		}
		return result
	}
	status := func(pending relayActionResult) relayActionResult {
		return callTraining[relayActionResult](t, session, "get_relay_action", map[string]string{"request_id": pending.RequestID})
	}
	wantRace := func(pending relayActionResult, want activityRace) {
		t.Helper()
		if got := status(pending); got.Status != "updated" || got.Race == nil || *got.Race != want || got.ApprovalURL != "" {
			t.Fatalf("unexpected race edit result: %+v, want %+v", got, want)
		}
	}
	for _, input := range []struct {
		args map[string]any
		msg  string
	}{
		{map[string]any{"activity_id": id}, "supply race_name"},
		{map[string]any{"activity_id": " ", "race_name": "Race"}, "valid activity_id"},
		{map[string]any{"activity_id": "missing", "race_name": "Race"}, "activity not found"},
		{map[string]any{"activity_id": id, "race_link": link}, "enter a race name"},
		{map[string]any{"activity_id": id, "race_name": "Race", "race_link": "/race"}, "HTTP or HTTPS"},
		{map[string]any{"activity_id": id, "race_name": nil, "race_link": nil}, "supply race_name"},
	} {
		actionTestError(t, session, "update_activity_race", input.args, input.msg)
	}
	first := race(map[string]any{"race_name": "  Sample <Race>  ", "race_link": link})
	actionTestBrowser(t, h, "GET", first.ApprovalURL, "", nil, 401, "Sign in")
	actionTestBrowser(t, h, "POST", first.ApprovalURL, adminOrigin, nil, 401, "Sign in")
	if feed := export(t, h); bytes.Contains(feed, []byte(link)) {
		t.Fatal("unapproved race was published")
	}

	begin := httptest.NewRequest("POST", adminOrigin+"/admin/api/register/begin", nil)
	begin.Header.Set("Origin", adminOrigin)
	begin.Header.Set("X-Bootstrap-Token", setupToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, begin)
	if w.Code != 200 {
		t.Fatalf("could not begin test passkey registration: %d", w.Code)
	}
	finish := httptest.NewRequest("POST", adminOrigin+"/admin/api/register/finish", bytes.NewReader(keyReply(t, w.Body.Bytes(), makeKey(t), true)))
	finish.Header.Set("Origin", adminOrigin)
	finish.Header.Set("Content-Type", "application/json")
	for _, cookie := range w.Result().Cookies() {
		finish.AddCookie(cookie)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, finish)
	var admin *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == sessionCookie {
			admin = cookie
		}
	}
	if w.Code != 204 || admin == nil {
		t.Fatalf("could not establish fixture passkey session: %d", w.Code)
	}

	approve := func(pending relayActionResult, text string) {
		t.Helper()
		actionTestBrowser(t, h, "POST", pending.ApprovalURL, adminOrigin, admin, 200, text)
	}
	actionTestBrowser(t, h, "GET", first.ApprovalURL, "", admin, 200, "Sample &lt;Race&gt;")
	actionTestBrowser(t, h, "POST", first.ApprovalURL, "https://wrong.example", admin, 403, "origin")
	if status(first).Status != "awaiting_approval" {
		t.Fatal("review GET or cross-origin POST approved a race edit")
	}
	approve(first, "Race details saved")
	wantRace(first, activityRace{Name: "Sample <Race>", URL: link})

	rename := race(map[string]any{"race_name": "Other Race"})
	relink := race(map[string]any{"race_name": nil, "race_link": nextLink})
	approve(relink, "Race details saved")
	wantRace(relink, activityRace{Name: "Sample <Race>", URL: nextLink})
	approve(rename, "Race details saved")
	wantRace(rename, activityRace{Name: "Other Race", URL: nextLink})
	actionTestError(t, session, "update_activity_race", map[string]any{"activity_id": id, "race_name": ""}, "enter a race name")

	// Link-only removal preserves the name. A link approved after the name is
	// removed must be validated against the newly committed state.
	staleLink := race(map[string]any{"race_link": link})
	unlink := race(map[string]any{"race_link": " "})
	actionTestBrowser(t, h, "GET", unlink.ApprovalURL, "", admin, 200, "<dd>Clear</dd>")
	approve(unlink, "Race details saved")
	wantRace(unlink, activityRace{Name: "Other Race"})

	clear := race(map[string]any{"race_name": "", "race_link": ""})
	approve(clear, "Race details saved")
	wantRace(clear, activityRace{})
	approve(staleLink, "enter a race name")
	if got := status(staleLink); got.Status != "failed" || got.Race != nil {
		t.Fatalf("stale approval returned %+v", got)
	}
	if feed := export(t, h); bytes.Contains(feed, []byte(`"race":`)) {
		t.Fatal("cleared race is still in the feed")
	}
	actionTestError(t, session, "get_relay_action", map[string]string{"request_id": "missing"}, "not found")
}

func TestMCPBlogBuildApproval(t *testing.T) {
	var mode, dispatches atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /actions/workflows/deploy.yml/runs":
			runs := `{"workflow_runs":[]}`
			if mode.Load() == 1 {
				runs = `{"workflow_runs":[{"id":42,"status":"queued"}]}`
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

	admin, err := newAdmin(postgresStore{}, ManagementConfig{
		Origin: adminOrigin, MCPAdminActionsEnabled: true, OpenSetup: true,
		BlogRepository: testBlogRepo, BlogToken: testBlogToken,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin.blog.api = github.URL + "/actions/"
	admin.keys.sessions["fixture-session"] = time.Now().Add(time.Hour)
	cookie := &http.Cookie{Name: sessionCookie, Value: "fixture-session"}
	mux := http.NewServeMux()
	admin.mount(mux)
	admin.mountMCP(mux, mockTrainingRepository{}, nil, actionTestToken)
	unauthorized := request(mux, http.MethodPost, "/mcp", "wrong-key", "application/json", strings.NewReader("{}"))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unexpected response to bad key: %d", unauthorized.Code)
	}
	session := trainingClient(t, mux, actionTestToken)
	checkRelayTools(t, session, map[string]bool{"trigger_blog_build": true, "update_activity_race": true, "get_relay_action": true})
	begin := func() relayActionResult {
		t.Helper()
		result := callTraining[relayActionResult](t, session, "trigger_blog_build", struct{}{})
		if result.Status != "awaiting_approval" || result.ApprovalURL == "" || result.RunID != 0 {
			t.Fatalf("unexpected pending build: %+v", result)
		}
		return result
	}
	result := func(pending relayActionResult, state string, id int64, runURL string) {
		t.Helper()
		got := callTraining[relayActionResult](t, session, "get_relay_action", map[string]string{"request_id": pending.RequestID})
		if got.Status != state || got.RunID != id || got.RunURL != runURL || got.ApprovalURL != "" {
			t.Fatalf("unexpected build outcome: %+v", got)
		}
	}
	first := begin()
	actionTestBrowser(t, mux, "GET", first.ApprovalURL, "", cookie, 200, "Confirm Pages build")
	actionTestBrowser(t, mux, "POST", first.ApprovalURL, adminOrigin, nil, 401, "Sign in")
	if dispatches.Load() != 0 {
		t.Fatal("dispatched an unapproved build")
	}
	actionTestBrowser(t, mux, "POST", first.ApprovalURL, adminOrigin, cookie, 200, "Pages build requested")
	actionTestBrowser(t, mux, "POST", first.ApprovalURL, adminOrigin, cookie, 200, "Pages build requested")
	result(first, "dispatched", 43, "https://github.com/example/blog/actions/runs/43")

	second := begin()
	actionTestBrowser(t, mux, "POST", second.ApprovalURL, adminOrigin, cookie, 200, "already active")
	result(second, "already_active", 43, "https://github.com/example/blog/actions/runs/43")
	mode.Store(1)
	active := begin()
	actionTestBrowser(t, mux, "POST", active.ApprovalURL, adminOrigin, cookie, 200, "already active")
	result(active, "already_active", 42, "https://github.com/example/blog/actions/runs/42")

	mode.Store(2)
	for range 2 {
		unknown := begin()
		actionTestBrowser(t, mux, "POST", unknown.ApprovalURL, adminOrigin, cookie, 200, "GitHub may have received")
		result(unknown, "unconfirmed", 0, "")
	}
	if got := dispatches.Load(); got != 2 {
		t.Fatalf("received %d dispatches, want one confirmed and one unconfirmed", got)
	}

	expired := begin()
	admin.actions.mu.Lock()
	admin.actions.pending[expired.RequestID].expires = time.Now().Add(-time.Second)
	admin.actions.mu.Unlock()
	actionTestBrowser(t, mux, "GET", expired.ApprovalURL, "", cookie, 404, "expired")
	actionTestBrowser(t, mux, "POST", expired.ApprovalURL, adminOrigin, cookie, 404, "expired")
	actionTestError(t, session, "get_relay_action", map[string]string{"request_id": expired.RequestID}, "expired")
	begin()
	admin.actions.mu.Lock()
	_, retained := admin.actions.pending[expired.RequestID]
	admin.actions.mu.Unlock()
	if retained {
		t.Fatal("old approval was retained")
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

	admin, err := newAdmin(postgresStore{}, ManagementConfig{Origin: adminOrigin}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	admin.mount(mux)
	admin.mountMCP(mux, mockTrainingRepository{}, nil, actionTestToken)
	checkRelayTools(t, trainingClient(t, mux, actionTestToken), nil)
	actionTestBrowser(t, mux, "GET", adminOrigin+relayActionPath+"example", "", nil, 404, "")
}
