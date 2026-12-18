package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/orangeboyChen/health-activity-relay/internal/trainingmcp"
	"gorm.io/gorm"
)

const trainingSummaryColumns = `id, kind, started, distance, minutes, run_distance, run_seconds,
	jsonb_build_object('title', data->'title', 'source', data->'source', 'ascentMeters', data->'ascentMeters') AS data`

func (s trainingMCPStore) SearchActivities(ctx context.Context, in trainingmcp.SearchInput) (trainingmcp.Page, error) {
	page := trainingmcp.Page{Activities: []trainingmcp.Activity{}}
	limit := in.Limit
	if limit == 0 {
		limit = 25
	}
	db := s.db.WithContext(ctx)
	query := db.Select(trainingSummaryColumns).Where("deleted = FALSE")
	from, to, _ := in.Dates()
	if !from.IsZero() {
		query = query.Where("started >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("started < ?", to)
	}
	if len(in.Kinds) != 0 {
		query = query.Where("kind IN ?", in.Kinds)
	}
	if in.Source != "" {
		linked := db.Model(&relaySourceRow{}).Select("activity_id").Where("source = ?", in.Source)
		query = query.Where("id IN (?)", linked)
	}
	const distance = "COALESCE(NULLIF(run_distance, 0), NULLIF(distance, 0)) * 1000"
	const duration = "COALESCE(NULLIF(run_seconds, 0), minutes * 60)"
	query = filterTrainingMetric(query, distance, in.MinDistance, in.MaxDistance)
	query = filterTrainingMetric(query, duration, in.MinDuration, in.MaxDuration)
	cursor, _ := in.CursorKey()
	if cursor.ID != "" {
		query = query.Where("started < ? OR (started = ? AND id > ?)", cursor.Started, cursor.Started, cursor.ID)
	}
	var rows []relayActivityRow
	err := query.Clauses(activityOrder()).Limit(limit + 1).Find(&rows).Error
	if err != nil {
		return page, err
	}
	for _, row := range rows[:min(limit, len(rows))] {
		item, err := trainingSummary(row)
		if err != nil {
			return page, err
		}
		page.Activities = append(page.Activities, item)
	}
	if len(rows) > limit {
		last := rows[limit-1]
		page.NextCursor, err = (trainingmcp.Cursor{Started: last.Started, ID: last.ID}).Encode()
		if err != nil {
			return page, err
		}
	}
	return page, nil
}

func filterTrainingMetric(query *gorm.DB, column string, from float64, to *float64) *gorm.DB {
	if from > 0 {
		query = query.Where(column+" >= ?", from)
	}
	if to != nil {
		query = query.Where(column+" <= ?", *to)
	}
	return query
}

func trainingSummary(row relayActivityRow) (trainingmcp.Activity, error) {
	var source activity
	if err := json.Unmarshal(row.Data, &source); err != nil {
		return trainingmcp.Activity{}, err
	}
	distance := row.MeasuredDistanceKM
	if distance <= 0 {
		distance = row.Distance
	}
	duration := row.MeasuredDurationSeconds
	if duration <= 0 {
		duration = row.Minutes * 60
	}
	return trainingmcp.Activity{
		ID: row.ID, Kind: row.Kind, Started: row.Started.In(blogActivityZone),
		Title: source.Title, Source: source.Source, Distance: trainingPositive(distance * 1000),
		Duration: duration, Ascent: source.AscentMeters,
	}, nil
}

type trainingMCPStore struct {
	postgresStore
	healthLimit, tcxLimit int64
}

func (s trainingMCPStore) loadTraining(ctx context.Context, id, source string) (trainingmcp.Activity, trainingOriginal, error) {
	var row relayActivityRow
	db := s.db.WithContext(ctx)
	if err := db.Select(trainingSummaryColumns).Where("id = ? AND deleted = FALSE", id).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return trainingmcp.Activity{}, trainingOriginal{}, trainingmcp.ErrActivityNotFound
		}
		return trainingmcp.Activity{}, trainingOriginal{}, err
	}
	item, err := trainingSummary(row)
	if err != nil {
		return item, trainingOriginal{}, err
	}
	query := db.Where("activity_id = ?", id)
	if source != "" {
		query = query.Where("source = ?", source)
	}
	var link relaySourceRow
	err = query.Order("CASE WHEN source_id = activity_id THEN 0 WHEN source = 'health' THEN 1 ELSE 2 END").
		Order("source, source_id").Take(&link).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return item, trainingOriginal{}, trainingmcp.ErrSourceNotFound
	}
	if err != nil {
		return item, trainingOriginal{}, err
	}
	file, body, err := s.download(ctx, link.OriginalID)
	if err != nil {
		return item, trainingOriginal{}, fmt.Errorf("read linked export: %v", err)
	}
	defer body.Close()
	limit := s.healthLimit
	if file.Type == "tcx" {
		limit = s.tcxLimit
	}
	raw, err := readStagedImport(body, limit)
	if err != nil {
		return item, trainingOriginal{}, err
	}
	data, err := parseTrainingOriginal(raw, file.Type, link)
	return item, data, err
}

func mountTrainingMCP(mux *http.ServeMux, token string, store trainingmcp.Repository, logger *slog.Logger) {
	if token != "" {
		mux.HandleFunc("/mcp", authorize(token, trainingmcp.NewHandler(store, logger).ServeHTTP))
	}
}

func (s trainingMCPStore) GetActivity(ctx context.Context, input trainingmcp.ActivityInput) (trainingmcp.Activity, error) {
	item, original, err := s.loadTraining(ctx, input.ActivityID, input.Source)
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

func (s trainingMCPStore) GetActivitySeries(ctx context.Context, input trainingmcp.SeriesInput) (trainingmcp.Series, error) {
	_, original, err := s.loadTraining(ctx, input.ActivityID, input.Source)
	if err != nil {
		return trainingmcp.Series{}, err
	}
	return original.series(input), nil
}
