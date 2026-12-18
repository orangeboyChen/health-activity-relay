package relay

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type trainingRepository interface {
	searchTraining(context.Context, trainingSearch) (trainingPage, error)
	loadTraining(context.Context, string, string) (trainingActivity, trainingOriginal, error)
}

type trainingID struct {
	ActivityID string `json:"activity_id" jsonschema:"Activity ID from search_activities"`
	Source     string `json:"source,omitempty" jsonschema:"Optional linked export source: health, tcx, zepp or xiaomi"`
}

type trainingRange struct {
	trainingID
	Axis       string   `json:"axis,omitempty" jsonschema:"elapsed_s (default) or distance_m"`
	From       float64  `json:"from,omitempty" jsonschema:"Inclusive lower bound in axis units"`
	To         *float64 `json:"to,omitempty" jsonschema:"Exclusive upper bound in axis units"`
	Step       float64  `json:"step,omitempty" jsonschema:"Optional sample spacing in axis units. Step counts are summed per bucket. Zero keeps source samples"`
	IncludeGPS bool     `json:"include_gps,omitempty" jsonschema:"Include GPS latitude and longitude in position samples"`
	Offset     int      `json:"offset,omitempty" jsonschema:"Page offset returned by a previous call with the same arguments"`
}

var errTrainingSource = errors.New("no matching linked export")

const trainingPageSize = 250

func mountTrainingMCP(mux *http.ServeMux, token string, store trainingRepository, logger *slog.Logger) {
	if token == "" {
		return
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "health-activity-relay", Version: "1"}, nil)
	tool := func(name, description string) *mcp.Tool {
		return &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	}
	mcp.AddTool(server, tool("search_activities", "Search your private workouts by sport, date, source, or distance and duration. Hidden blog activities are included."), func(ctx context.Context, _ *mcp.CallToolRequest, input trainingSearch) (*mcp.CallToolResult, *trainingPage, error) {
		if err := input.validate(); err != nil {
			return nil, nil, err
		}
		page, err := store.searchTraining(ctx, input)
		return nil, &page, trainingToolError(logger, err)
	})
	mcp.AddTool(server, tool("get_activity", "Read a workout summary with available heart rate, ascent, running cadence, steps, energy, effort, and recorded laps or splits."), func(ctx context.Context, _ *mcp.CallToolRequest, input trainingID) (*mcp.CallToolResult, *trainingActivity, error) {
		item, err := loadTrainingActivity(ctx, store, input)
		return nil, &item, trainingToolError(logger, err)
	})
	mcp.AddTool(server, tool("get_activity_series", "Read timestamped heart rate, step counts, and route samples with altitude, speed, and cadence when available. Use elapsed time or distance_m to align the streams. GPS coordinates are optional."), func(ctx context.Context, _ *mcp.CallToolRequest, input trainingRange) (*mcp.CallToolResult, *trainingSeries, error) {
		if err := input.validate(); err != nil {
			return nil, nil, err
		}
		if err := input.trainingID.validate(); err != nil {
			return nil, nil, err
		}
		_, original, err := store.loadTraining(ctx, input.ActivityID, input.Source)
		if err != nil {
			return nil, nil, trainingToolError(logger, err)
		}
		series := original.series(input)
		return nil, &series, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, CrossOriginProtection: http.NewCrossOriginProtection(),
	})
	mux.HandleFunc("/mcp", authorize(token, func(w http.ResponseWriter, r *http.Request) {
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
	}))
}

func loadTrainingActivity(ctx context.Context, store trainingRepository, input trainingID) (trainingActivity, error) {
	if err := input.validate(); err != nil {
		return trainingActivity{}, err
	}
	item, original, err := store.loadTraining(ctx, input.ActivityID, input.Source)
	if err == nil {
		item.ElapsedSeconds = original.ElapsedSeconds
		item.AvgHeartRate = original.AvgHeartRate
		item.MaxHeartRate = original.MaxHeartRate
		item.Splits = original.Splits
		item.Segments = original.Segments
		item.Recorded = original.Recorded
		item.PauseEvents = original.PauseEvents
		item.ExportSource = original.Source
	}
	return item, err
}

func trainingToolError(logger *slog.Logger, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNotFound), errors.Is(err, errTrainingSource), errors.Is(err, errTrainingArgument):
		return err
	default:
		logger.Warn("unable to read training data", "error", err)
		return errors.New("training data is currently unavailable")
	}
}
