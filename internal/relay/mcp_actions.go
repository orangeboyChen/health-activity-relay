package relay

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type raceUpdateInput struct {
	ActivityID string  `json:"activity_id" jsonschema:"Activity ID from search_activities"`
	Name       *string `json:"race_name,omitempty" jsonschema:"New race name. Omit or use null to keep it. Use an empty string to clear it"`
	Link       *string `json:"race_link,omitempty" jsonschema:"Full HTTP or HTTPS race link. Omit or use null to keep it. Use an empty string to clear it"`
}

func (in raceUpdateInput) apply(current activityRace) (activityRace, error) {
	if in.Name != nil {
		current.Name = strings.TrimSpace(*in.Name)
	}
	if in.Link != nil {
		current.URL = strings.TrimSpace(*in.Link)
	}
	return current, current.validate()
}

type raceUpdateResult struct {
	ActivityID string       `json:"activity_id"`
	Race       activityRace `json:"race"`
}

type blogBuildResult struct {
	Status  string `json:"status"`
	RunID   int64  `json:"run_id,omitempty"`
	RunURL  string `json:"run_url,omitempty"`
	Message string `json:"message,omitempty"`
}

type mcpAdminActions struct {
	store postgresStore
	blog  *blogDeployment
}

func (a mcpAdminActions) register(server *mcp.Server) {
	destructive, openWorld, closedWorld := true, true, false
	mcp.AddTool(server, &mcp.Tool{
		Name:        "build_blog",
		Description: "Build the blog using the same workflow as the Relay admin. If a GitHub Actions run is already active, return its link.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &openWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, *blogBuildResult, error) {
		result, err := a.blog.buildBlog(ctx)
		return nil, result, err
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_activity_race",
		Description: "Update the race name or race link of one activity and return the saved values. Race details can appear in the blog feed. To remove a race with a link, supply empty strings for both fields.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true, OpenWorldHint: &closedWorld},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input raceUpdateInput) (*mcp.CallToolResult, *raceUpdateResult, error) {
		result, err := a.updateRace(ctx, input)
		return nil, result, err
	})
}

func (a mcpAdminActions) updateRace(ctx context.Context, in raceUpdateInput) (*raceUpdateResult, error) {
	if strings.TrimSpace(in.ActivityID) == "" || len(in.ActivityID) > 1024 || strings.ContainsRune(in.ActivityID, 0) {
		return nil, errors.New("supply a valid activity_id")
	}
	if in.Name == nil && in.Link == nil {
		return nil, errors.New("supply race_name, race_link, or both")
	}
	race, err := a.store.changeActivityRace(ctx, in.ActivityID, in.apply)
	var validation raceValidationError
	switch {
	case err == nil:
		return &raceUpdateResult{ActivityID: in.ActivityID, Race: race}, nil
	case errors.As(err, &validation):
		return nil, validation
	case errors.Is(err, errNotFound), errors.Is(err, errDeletedActivity):
		return nil, errors.New("activity not found")
	default:
		return nil, errors.New("race details are currently unavailable")
	}
}

func (b *blogDeployment) buildBlog(ctx context.Context) (*blogBuildResult, error) {
	if b == nil {
		return nil, errors.New("blog build is unavailable")
	}
	id, dispatched, err := b.findOrDispatch(ctx, true)
	if errors.Is(err, errBlogDispatchUnconfirmed) {
		return &blogBuildResult{
			Status:  "unconfirmed",
			Message: "GitHub may have received the dispatch. Check GitHub Actions before requesting another build.",
		}, nil
	}
	if err != nil {
		return nil, errors.New("could not check or start the Pages workflow")
	}
	status := "already_active"
	if dispatched {
		status = "dispatched"
	}
	return &blogBuildResult{Status: status, RunID: id, RunURL: b.runURL(id)}, nil
}
