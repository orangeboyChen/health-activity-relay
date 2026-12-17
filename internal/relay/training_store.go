package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

var errTrainingArgument = errors.New("invalid training query")

type trainingSearch struct {
	Kinds       []string `json:"kinds,omitempty" jsonschema:"Sport types, for example run or treadmill"`
	Source      string   `json:"source,omitempty" jsonschema:"Linked export source: health, tcx, zepp or xiaomi"`
	From        string   `json:"date_from,omitempty" jsonschema:"Inclusive Asia/Shanghai date (YYYY-MM-DD)"`
	To          string   `json:"date_to,omitempty" jsonschema:"Exclusive Asia/Shanghai date (YYYY-MM-DD)"`
	MinDistance float64  `json:"min_distance_m,omitempty"`
	MaxDistance *float64 `json:"max_distance_m,omitempty"`
	MinDuration float64  `json:"min_duration_s,omitempty"`
	MaxDuration *float64 `json:"max_duration_s,omitempty"`
	Limit       int      `json:"limit,omitempty" jsonschema:"Page size, default 25, maximum 100"`
	Cursor      string   `json:"cursor,omitempty" jsonschema:"next_cursor from a previous search with the same filters"`
}

type trainingCursor struct {
	Started time.Time `json:"started"`
	ID      string    `json:"id"`
}

type trainingPage struct {
	Activities []trainingActivity `json:"activities"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

const trainingSummaryColumns = `id, kind, started, distance, minutes, run_distance, run_seconds,
	jsonb_build_object('title', data->'title', 'source', data->'source', 'ascentMeters', data->'ascentMeters') AS data`

type trainingActivity struct {
	ID             string                   `json:"activity_id"`
	Kind           string                   `json:"kind"`
	Started        time.Time                `json:"started_at"`
	Title          string                   `json:"title,omitempty"`
	Source         string                   `json:"source,omitempty"`
	ExportSource   string                   `json:"export_source,omitempty"`
	Distance       *float64                 `json:"distance_m"`
	Duration       float64                  `json:"duration_s"`
	Ascent         *float64                 `json:"ascent_m"`
	ElapsedSeconds *float64                 `json:"elapsed_s,omitempty"`
	AvgHeartRate   *float64                 `json:"avg_heart_rate_bpm,omitempty"`
	MaxHeartRate   *float64                 `json:"max_heart_rate_bpm,omitempty"`
	Splits         []trainingSplit          `json:"splits,omitempty"`
	Segments       []trainingSplit          `json:"segments,omitempty"`
	Recorded       *trainingRecordedMetrics `json:"recorded_metrics,omitempty"`
	PauseEvents    []trainingPauseEvent     `json:"pause_events,omitempty"`
}

func (in trainingID) validate() error {
	if strings.TrimSpace(in.ActivityID) == "" || len(in.ActivityID) > 1024 || !trainingSource(in.Source) {
		return fmt.Errorf("%w: supply an activity_id and a supported source", errTrainingArgument)
	}
	return nil
}

func trainingSource(source string) bool {
	switch source {
	case "", "health", "tcx", "zepp", "xiaomi":
		return true
	default:
		return false
	}
}

func trainingBounds(from float64, to *float64) bool {
	return from >= 0 && (to == nil || *to >= from)
}

func (in trainingSearch) validate() error {
	if !trainingSource(in.Source) || len(in.Kinds) > 24 || in.Limit < 0 || in.Limit > 100 ||
		!trainingBounds(in.MinDistance, in.MaxDistance) || !trainingBounds(in.MinDuration, in.MaxDuration) {
		return fmt.Errorf("%w: invalid source, filters, or page size", errTrainingArgument)
	}
	if _, _, err := in.dates(); err != nil {
		return err
	}
	_, err := in.cursor()
	return err
}

func (in trainingSearch) dates() (time.Time, time.Time, error) {
	var from, to time.Time
	for _, bound := range []struct {
		value string
		date  *time.Time
	}{{in.From, &from}, {in.To, &to}} {
		if bound.value == "" {
			continue
		}
		date, err := time.ParseInLocation(time.DateOnly, bound.value, blogActivityZone)
		if err != nil {
			return from, to, fmt.Errorf("%w: use YYYY-MM-DD for date filters", errTrainingArgument)
		}
		*bound.date = date
	}
	if !from.IsZero() && !to.IsZero() && !to.After(from) {
		return from, to, fmt.Errorf("%w: date_to must follow date_from", errTrainingArgument)
	}
	return from, to, nil
}

func (in trainingSearch) cursor() (trainingCursor, error) {
	var cursor trainingCursor
	if in.Cursor == "" {
		return cursor, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(in.Cursor)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == "" || cursor.Started.IsZero() {
		return cursor, fmt.Errorf("%w: invalid cursor", errTrainingArgument)
	}
	return cursor, nil
}

func (s postgresStore) searchTraining(ctx context.Context, in trainingSearch) (trainingPage, error) {
	page := trainingPage{Activities: []trainingActivity{}}
	limit := in.Limit
	if limit == 0 {
		limit = 25
	}
	db := s.db.WithContext(ctx)
	query := db.Select(trainingSummaryColumns).Where("deleted = FALSE")
	from, to, _ := in.dates()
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
	cursor, _ := in.cursor()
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
		raw, err := json.Marshal(trainingCursor{Started: last.Started, ID: last.ID})
		if err != nil {
			return page, err
		}
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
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

func trainingSummary(row relayActivityRow) (trainingActivity, error) {
	var source activity
	if err := json.Unmarshal(row.Data, &source); err != nil {
		return trainingActivity{}, err
	}
	distance := row.MeasuredDistanceKM
	if distance <= 0 {
		distance = row.Distance
	}
	duration := row.MeasuredDurationSeconds
	if duration <= 0 {
		duration = row.Minutes * 60
	}
	return trainingActivity{
		ID: row.ID, Kind: row.Kind, Started: row.Started.In(blogActivityZone),
		Title: source.Title, Source: source.Source, Distance: trainingPositive(distance * 1000),
		Duration: duration, Ascent: source.AscentMeters,
	}, nil
}

type trainingMCPStore struct {
	postgresStore
	healthLimit, tcxLimit int64
}

func (s trainingMCPStore) loadTraining(ctx context.Context, id, source string) (trainingActivity, trainingOriginal, error) {
	var row relayActivityRow
	db := s.db.WithContext(ctx)
	if err := db.Select(trainingSummaryColumns).Where("id = ? AND deleted = FALSE", id).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return trainingActivity{}, trainingOriginal{}, errNotFound
		}
		return trainingActivity{}, trainingOriginal{}, err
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
		return item, trainingOriginal{}, errTrainingSource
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
