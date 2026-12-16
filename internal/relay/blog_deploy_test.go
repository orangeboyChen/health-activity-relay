package relay

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testBlogRepo = "example/blog"
const testBlogToken = "example-github-token"

func TestBlogDeploymentConfiguration(t *testing.T) {
	for _, test := range []struct {
		repo, token string
		invalid     bool
	}{
		{},
		{testBlogRepo, testBlogToken, false},
		{testBlogRepo, "", true},
		{"", testBlogToken, true},
		{"example/..", testBlogToken, true},
		{"https://github.com/example/blog", testBlogToken, true},
		{testBlogRepo, "invalid token", true},
	} {
		blog, err := newBlogDeployment(test.repo, test.token)
		if (err != nil) != test.invalid || (blog != nil) != (!test.invalid && test.repo != "") {
			t.Errorf("unexpected config result for %q: enabled = %v, error = %v", test.repo, blog != nil, err)
		}
	}
}

func TestAdminBlogDeployment(t *testing.T) {
	var phase atomic.Int32
	var dispatches atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testBlogToken ||
			r.Header.Get("X-GitHub-Api-Version") != "2026-03-10" ||
			r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Error("missing GitHub API headers")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /actions/workflows/deploy.yml/runs":
			if r.URL.Query().Get("branch") != "main" {
				t.Error("expected workflow runs for main")
			}
			body := `{"workflow_runs":[{"id":8,"status":"completed"}]}`
			if phase.Load() == 1 {
				body = `{"workflow_runs":[{"id":8,"status":"completed"},{"id":9,"status":"in_progress"}]}`
			}
			_, _ = io.WriteString(w, body)
		case "POST /actions/workflows/deploy.yml/dispatches":
			var body map[string]string
			if r.Header.Get("Content-Type") != "application/json" ||
				json.NewDecoder(r.Body).Decode(&body) != nil || body["ref"] != "main" {
				t.Error("expected a JSON dispatch for main")
			}
			dispatches.Add(1)
			_, _ = io.WriteString(w, `{"workflow_run_id":10,"html_url":"https://untrusted.example/"}`)
		case "GET /actions/runs/10":
			switch phase.Load() {
			case 3:
				_, _ = io.WriteString(w, `{"id":10,"status":"in_progress"}`)
			case 4:
				_, _ = io.WriteString(w, `{"id":10,"status":"completed"}`)
			default:
				http.NotFound(w, r)
			}
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)
	blog, err := newBlogDeployment(testBlogRepo, testBlogToken)
	if err != nil {
		t.Fatal(err)
	}
	blog.api = github.URL + "/actions/"
	admin := &adminService{
		blog: blog, origin: adminOrigin, host: "activity.example.internal", logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		keys: &passkeys{openSetup: true, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}},
	}
	mux := http.NewServeMux()
	admin.mount(mux)
	request := func(method, origin string, signedIn bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, adminOrigin+"/admin/api/blog-deploy", nil)
		r.Header.Set("Origin", origin)
		if signedIn {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "session"})
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int, body string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), body) {
			t.Errorf("got %d %q, want %d and %q", w.Code, w.Body, status, body)
		}
	}
	check(request(http.MethodGet, "", false), 401, "sign in")
	check(request(http.MethodPost, adminOrigin, false), 401, "sign in")
	check(request(http.MethodPost, "https://other.example", true), 403, "origin")
	check(request(http.MethodGet, "", true), 200, `"runURL":null`)
	phase.Store(1)
	const otherRun = `"runURL":"https://github.com/example/blog/actions/runs/9"`
	check(request(http.MethodGet, "", true), 200, otherRun)
	check(request(http.MethodPost, adminOrigin, true), 200, otherRun)
	phase.Store(2)
	const newRun = `"runURL":"https://github.com/example/blog/actions/runs/10"`
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- request(http.MethodPost, adminOrigin, true) }()
	}
	for range 2 {
		check(<-responses, 200, newRun)
	}
	check(request(http.MethodGet, "", true), 200, newRun)
	phase.Store(3)
	check(request(http.MethodGet, "", true), 200, newRun)
	phase.Store(4)
	check(request(http.MethodGet, "", true), 200, `"runURL":null`)
	if got := dispatches.Load(); got != 1 {
		t.Fatalf("GitHub received %d dispatches, want 1", got)
	}
}

func TestBlogDeploymentUnconfirmedDispatch(t *testing.T) {
	var reply atomic.Int32
	reply.Store(http.StatusBadGateway)
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(int(reply.Swap(http.StatusTeapot)))
			return
		}
		_, _ = io.WriteString(w, `{"workflow_runs":[]}`)
	}))
	t.Cleanup(github.Close)
	blog, err := newBlogDeployment(testBlogRepo, testBlogToken)
	if err != nil {
		t.Fatal(err)
	}
	blog.api = github.URL + "/"
	for range 2 {
		if id, err := blog.run(t.Context(), true); id != 0 || err != errBlogDispatchUnconfirmed {
			t.Fatalf("got run %d, error %v, want an unconfirmed dispatch", id, err)
		}
	}
}
