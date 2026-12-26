// Package trainingmcp defines the training tools and their HTTP transport.
package trainingmcp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	ErrActivityNotFound = errors.New("not found")
	ErrSourceNotFound   = errors.New("no matching linked export")
)

type Repository interface {
	SearchActivities(context.Context, SearchInput) (Page, error)
	GetActivity(context.Context, ActivityInput) (Activity, error)
	GetActivitySeries(context.Context, SeriesInput) (Series, error)
}

func NewHandler(store Repository, logger *slog.Logger, register ...func(*mcp.Server)) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "health-activity-relay", Version: "1"}, nil)
	tool := func(name, description string) *mcp.Tool {
		return &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	}
	mcp.AddTool(server, tool("search_activities", "Search your private workouts by sport, date, source, or distance and duration. Hidden blog activities are included."), func(ctx context.Context, _ *mcp.CallToolRequest, input SearchInput) (*mcp.CallToolResult, *Page, error) {
		if err := input.Validate(); err != nil {
			return nil, nil, err
		}
		page, err := store.SearchActivities(ctx, input)
		return nil, &page, trainingToolError(logger, err)
	})
	mcp.AddTool(server, tool("get_activity", "Read a workout summary with available heart rate, ascent, running cadence, steps, energy, effort, and recorded laps or splits."), func(ctx context.Context, _ *mcp.CallToolRequest, input ActivityInput) (*mcp.CallToolResult, *Activity, error) {
		if err := input.Validate(); err != nil {
			return nil, nil, err
		}
		item, err := store.GetActivity(ctx, input)
		return nil, &item, trainingToolError(logger, err)
	})
	mcp.AddTool(server, tool("get_activity_series", "Read timestamped heart rate, step counts, and route samples with altitude, speed, and cadence when available. Use elapsed time or distance_m to align the streams. GPS coordinates are optional."), func(ctx context.Context, _ *mcp.CallToolRequest, input SeriesInput) (*mcp.CallToolResult, *Series, error) {
		if err := input.Validate(); err != nil {
			return nil, nil, err
		}
		series, err := store.GetActivitySeries(ctx, input)
		return nil, &series, trainingToolError(logger, err)
	})
	for _, addTools := range register {
		addTools(server)
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, CrossOriginProtection: http.NewCrossOriginProtection(),
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Native MCP clients do not send Origin. Reject browser requests that
		// claim a different origin, even if they also send a valid token.
		if r.Header.Get("Origin") != "" {
			http.Error(w, "browser origins are unsupported", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func trainingToolError(logger *slog.Logger, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrActivityNotFound), errors.Is(err, ErrSourceNotFound), errors.Is(err, ErrInvalidQuery):
		return err
	default:
		logger.Warn("unable to read training data", "error", err)
		return errors.New("training data is currently unavailable")
	}
}
