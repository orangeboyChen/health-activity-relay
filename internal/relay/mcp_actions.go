package relay

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	relayActionPath  = "/admin/mcp-actions/"
	relayActionTTL   = 10 * time.Minute
	relayActionLimit = 64
)

//go:embed admin/mcp-action.html
var relayActionHTML string

var relayActionPage = template.Must(template.New("action").Funcs(template.FuncMap{
	"raceField": func(value *string) string {
		if *value == "" {
			return "Clear"
		}
		return *value
	},
}).Parse(relayActionHTML))

type raceUpdateInput struct {
	ActivityID string  `json:"activity_id" jsonschema:"Activity ID from search_activities"`
	Name       *string `json:"race_name,omitempty" jsonschema:"Supply a new race name or an empty string to clear it. Omit or use null to keep the existing name"`
	Link       *string `json:"race_link,omitempty" jsonschema:"Supply an HTTP or HTTPS link or an empty string to clear it. Omit or use null to keep the existing link"`
}

func (in raceUpdateInput) apply(current activityRace) (activityRace, error) {
	if in.Name != nil {
		current.Name = *in.Name
	}
	if in.Link != nil {
		current.URL = *in.Link
	}
	return current.validated()
}

type relayActionResult struct {
	RequestID   string        `json:"request_id"`
	Status      string        `json:"status"`
	ApprovalURL string        `json:"approval_url,omitempty"`
	ActivityID  string        `json:"activity_id,omitempty"`
	Race        *activityRace `json:"race,omitempty"`
	RunID       int64         `json:"run_id,omitempty"`
	RunURL      string        `json:"run_url,omitempty"`
	Message     string        `json:"message,omitempty"`
}

type relayAction struct {
	Title   string
	Repo    string
	Edit    *raceUpdateInput
	Result  relayActionResult
	expires time.Time
}

type relayActions struct {
	admin   *adminService
	mu      sync.Mutex
	pending map[string]*relayAction
}

func (a *relayActions) register(server *mcp.Server) {
	if a == nil {
		return
	}
	if a.admin.blog != nil {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "trigger_blog_build",
			Description: "Request a Pages build using the configured Relay workflow. Ask the user to open approval_url and confirm with their Relay admin session. Then call get_relay_action with request_id to check the dispatch result.",
		}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, *relayActionResult, error) {
			result, err := a.request("Deploy to Pages", nil)
			return nil, result, err
		})
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_activity_race",
		Description: "Request a Race name or Race link edit for a specific activity. Omit a field or use null to keep its value. To remove a race with a link, pass empty strings for both fields. Ask the user to open approval_url and confirm with their Relay admin session. Then check get_relay_action.",
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: new(bool)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input raceUpdateInput) (*mcp.CallToolResult, *relayActionResult, error) {
		result, err := a.requestRaceUpdate(ctx, input)
		return nil, result, err
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_relay_action", Description: "Read the approval state or result of a Relay admin action. Use the request_id returned by its request tool.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, input struct {
		RequestID string `json:"request_id"`
	}) (*mcp.CallToolResult, *relayActionResult, error) {
		action, ok := a.lookup(input.RequestID)
		if !ok {
			return nil, nil, errors.New("Relay action not found or expired")
		}
		return nil, &action.Result, nil
	})
}

func (a *relayActions) requestRaceUpdate(ctx context.Context, in raceUpdateInput) (*relayActionResult, error) {
	if strings.TrimSpace(in.ActivityID) == "" || len(in.ActivityID) > 1024 || strings.ContainsRune(in.ActivityID, 0) {
		return nil, errors.New("supply a valid activity_id")
	}
	if in.Name == nil && in.Link == nil {
		return nil, errors.New("supply race_name, race_link, or both")
	}
	row, err := activityRaceRow(a.admin.store.db.WithContext(ctx), in.ActivityID)
	if err != nil {
		return nil, relayRaceToolError(err)
	}
	race, err := in.apply(activityRace{Name: row.RaceName, URL: row.RaceURL})
	if err != nil {
		return nil, err
	}
	// Display and apply the same normalized values for the fields selected for editing.
	if in.Name != nil {
		in.Name = &race.Name
	}
	if in.Link != nil {
		in.Link = &race.URL
	}
	return a.request("Update race details", &in)
}

func relayRaceToolError(err error) error {
	if errors.Is(err, errNotFound) || errors.Is(err, errDeletedActivity) {
		return errors.New("activity not found")
	}
	return errors.New("race details are currently unavailable")
}

func (a *relayActions) request(title string, edit *raceUpdateInput) (*relayActionResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for id, action := range a.pending {
		if now.After(action.expires) && action.Result.Status != "running" {
			delete(a.pending, id)
		}
	}
	if len(a.pending) >= relayActionLimit {
		return nil, errors.New("too many Relay actions, try again after older requests expire")
	}
	id := rand.Text()
	result := relayActionResult{RequestID: id, Status: "awaiting_approval", ApprovalURL: a.admin.origin + relayActionPath + id}
	if edit != nil {
		result.ActivityID = edit.ActivityID
	}
	action := &relayAction{Title: title, Edit: edit, Result: result, expires: now.Add(relayActionTTL)}
	if edit == nil {
		action.Repo = a.admin.blog.repo
	}
	a.pending[id] = action
	return &result, nil
}

func (a *relayActions) lookup(id string) (relayAction, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	action, ok := a.pending[id]
	if !ok || (time.Now().After(action.expires) && action.Result.Status != "running") {
		return relayAction{}, false
	}
	return *action, true
}

func (a *relayActions) review(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !a.admin.keys.signedIn(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = relayActionPage.Execute(w, nil)
		return
	}
	id := r.PathValue("id")
	var action relayAction
	var ok bool
	if r.Method == http.MethodPost {
		action, ok = a.approve(r.Context(), id)
	} else {
		action, ok = a.lookup(id)
	}
	if !ok {
		http.Error(w, "Relay action not found or expired", http.StatusNotFound)
		return
	}
	_ = relayActionPage.Execute(w, action)
}

func (a *relayActions) approve(ctx context.Context, id string) (relayAction, bool) {
	a.mu.Lock()
	action, ok := a.pending[id]
	if !ok || (time.Now().After(action.expires) && action.Result.Status != "running") {
		a.mu.Unlock()
		return relayAction{}, false
	}
	if action.Result.Status != "awaiting_approval" {
		snapshot := *action
		a.mu.Unlock()
		return snapshot, true
	}
	action.Result.Status = "running"
	action.Result.ApprovalURL = ""
	result, edit := action.Result, action.Edit
	a.mu.Unlock()

	// Finish a bounded, explicitly approved action if the browser disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if edit != nil {
		a.updateRace(ctx, &result, *edit)
	} else {
		a.deploy(ctx, &result)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	action.Result = result
	action.expires = time.Now().Add(relayActionTTL)
	return *action, true
}

func (a *relayActions) updateRace(ctx context.Context, result *relayActionResult, edit raceUpdateInput) {
	var validationErr error
	race, err := a.admin.store.changeActivityRace(ctx, edit.ActivityID, func(current activityRace) (activityRace, error) {
		next, err := edit.apply(current)
		validationErr = err
		return next, err
	})
	if err != nil {
		result.Status, result.Message = "failed", relayRaceToolError(err).Error()
		if validationErr != nil {
			result.Message = validationErr.Error()
		}
		return
	}
	result.Status, result.Race = "updated", &race
}

func (a *relayActions) deploy(ctx context.Context, result *relayActionResult) {
	blog := a.admin.blog
	id, dispatched, err := blog.findOrDispatch(ctx, true)
	switch {
	case errors.Is(err, errBlogDispatchUnconfirmed):
		result.Status = "unconfirmed"
		result.Message = "GitHub may have received the dispatch. Check GitHub Actions before requesting another build."
	case err != nil:
		result.Status, result.Message = "failed", "Could not check or start the Pages workflow."
	default:
		result.Status = "already_active"
		if dispatched {
			result.Status = "dispatched"
		}
		result.RunID, result.RunURL = id, blog.runURL(id)
	}
}
