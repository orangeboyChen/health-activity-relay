package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const githubRunVisibility = 30 * time.Second

var githubRepoName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

type blogDeployment struct {
	repo, token, api string
	client           *http.Client

	mu          sync.Mutex
	runID       int64
	visibleBy   time.Time
	uncertainBy time.Time
}

func newBlogDeployment(repo, token string) (*blogDeployment, error) {
	if repo == "" && token == "" {
		return nil, nil
	}
	_, name, _ := strings.Cut(repo, "/")
	if !githubRepoName.MatchString(repo) || name == "." || name == ".." || !validToken(token) {
		return nil, errors.New("set BLOG_GITHUB_REPOSITORY to owner/repository and BLOG_GITHUB_TOKEN to a GitHub token")
	}
	return &blogDeployment{
		repo: repo, token: token, api: "https://api.github.com/repos/" + repo + "/actions/",
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

type githubRun struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}

func (b *blogDeployment) github(ctx context.Context, method, path string, output any) (int, error) {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"ref":"main"}`)
	}
	request, err := http.NewRequestWithContext(ctx, method, b.api+path, body)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+b.token)
	request.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := b.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, fmt.Errorf("GitHub Actions returned HTTP %d", response.StatusCode)
	}
	return response.StatusCode, json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(output)
}

// activeRun is called under mu. Read the dispatched run directly while it may
// be absent from the workflow list or an older in-progress run appears there.
func (b *blogDeployment) activeRun(ctx context.Context) (int64, error) {
	if b.runID != 0 {
		var run githubRun
		status, err := b.github(ctx, http.MethodGet, "runs/"+strconv.FormatInt(b.runID, 10), &run)
		if status == http.StatusNotFound {
			if time.Now().Before(b.visibleBy) {
				return b.runID, nil
			}
		} else {
			if err != nil {
				return 0, err
			}
			if run.ID != b.runID || run.Status == "" {
				return 0, errors.New("GitHub Actions returned invalid run details")
			}
			if run.Status != "completed" {
				return b.runID, nil
			}
		}
		b.runID = 0
	}

	var list struct {
		Runs []githubRun `json:"workflow_runs"`
	}
	_, err := b.github(ctx, http.MethodGet, "workflows/deploy.yml/runs?branch=main&per_page=100", &list)
	if err != nil {
		return 0, err
	}
	if list.Runs == nil {
		return 0, errors.New("GitHub Actions returned an invalid workflow run list")
	}
	for _, run := range list.Runs {
		if run.ID > 0 && run.Status != "completed" && run.Status != "" {
			return run.ID, nil
		}
	}
	return 0, nil
}

var errBlogDispatchUnconfirmed = errors.New("A deployment request is awaiting confirmation from GitHub. Try again shortly.")

func (b *blogDeployment) run(ctx context.Context, deploy bool) (int64, error) {
	id, _, err := b.findOrDispatch(ctx, deploy)
	return id, err
}

// findOrDispatch reports whether this call created a run. A run already in
// progress may have fetched the feed before a newly imported activity committed.
func (b *blogDeployment) findOrDispatch(ctx context.Context, deploy bool) (int64, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	id, err := b.activeRun(ctx)
	if err != nil || id != 0 || !deploy {
		return id, false, err
	}
	if time.Now().Before(b.uncertainBy) {
		return 0, false, errBlogDispatchUnconfirmed
	}

	var dispatch struct {
		ID int64 `json:"workflow_run_id"`
	}
	// Let the bounded request finish if the browser closes after sending it.
	status, err := b.github(context.WithoutCancel(ctx), http.MethodPost, "workflows/deploy.yml/dispatches", &dispatch)
	if err == nil && dispatch.ID > 0 {
		b.runID = dispatch.ID
		b.visibleBy = time.Now().Add(githubRunVisibility)
		return b.runID, true, nil
	}
	if status == 0 || status >= 500 || (status >= 200 && status < 300) {
		// GitHub may have accepted the deployment before the response failed.
		b.uncertainBy = time.Now().Add(githubRunVisibility)
		return 0, false, errBlogDispatchUnconfirmed
	}
	return 0, false, err
}

func (b *blogDeployment) runURL(id int64) string {
	return "https://github.com/" + b.repo + "/actions/runs/" + strconv.FormatInt(id, 10)
}

func (a *adminService) blogDeploy(w http.ResponseWriter, r *http.Request) {
	if !a.keys.signedIn(r) {
		http.Error(w, "sign in with your passkey", http.StatusUnauthorized)
		return
	}
	id, err := a.blog.run(r.Context(), r.Method == http.MethodPost)
	if errors.Is(err, errBlogDispatchUnconfirmed) {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if err != nil {
		a.logger.Warn("unable to check or deploy blog", "error", err)
		http.Error(w, "Could not check or deploy the blog on GitHub Actions.", http.StatusBadGateway)
		return
	}
	var runURL *string
	if id > 0 {
		link := a.blog.runURL(id)
		runURL = &link
	}
	writeJSON(w, map[string]*string{"runURL": runURL})
}
