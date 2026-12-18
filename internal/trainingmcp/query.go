package trainingmcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var ErrInvalidQuery = errors.New("invalid training query")
var dateZone = time.FixedZone("Asia/Shanghai", 8*60*60)

const SeriesPageSize = 250

type SearchInput struct {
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

type Cursor struct {
	Started time.Time `json:"started"`
	ID      string    `json:"id"`
}

type ActivityInput struct {
	ActivityID string `json:"activity_id" jsonschema:"Activity ID from search_activities"`
	Source     string `json:"source,omitempty" jsonschema:"Optional linked export source: health, tcx, zepp or xiaomi"`
}

type SeriesInput struct {
	ActivityInput
	Axis       string   `json:"axis,omitempty" jsonschema:"elapsed_s (default) or distance_m"`
	From       float64  `json:"from,omitempty" jsonschema:"Inclusive lower bound in axis units"`
	To         *float64 `json:"to,omitempty" jsonschema:"Exclusive upper bound in axis units"`
	Step       float64  `json:"step,omitempty" jsonschema:"Optional sample spacing in axis units. Step counts are summed per bucket. Zero keeps source samples"`
	IncludeGPS bool     `json:"include_gps,omitempty" jsonschema:"Include GPS latitude and longitude in position samples"`
	Offset     int      `json:"offset,omitempty" jsonschema:"Page offset returned by a previous call with the same arguments"`
}

func (in ActivityInput) Validate() error {
	if strings.TrimSpace(in.ActivityID) == "" || len(in.ActivityID) > 1024 || !trainingSource(in.Source) {
		return fmt.Errorf("%w: supply an activity_id and a supported source", ErrInvalidQuery)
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

func (in SearchInput) Validate() error {
	if !trainingSource(in.Source) || len(in.Kinds) > 24 || in.Limit < 0 || in.Limit > 100 ||
		!trainingBounds(in.MinDistance, in.MaxDistance) || !trainingBounds(in.MinDuration, in.MaxDuration) {
		return fmt.Errorf("%w: invalid source, filters, or page size", ErrInvalidQuery)
	}
	if _, _, err := in.Dates(); err != nil {
		return err
	}
	_, err := in.CursorKey()
	return err
}

func (in SearchInput) Dates() (time.Time, time.Time, error) {
	var from, to time.Time
	for _, bound := range []struct {
		value string
		date  *time.Time
	}{{in.From, &from}, {in.To, &to}} {
		if bound.value == "" {
			continue
		}
		date, err := time.ParseInLocation(time.DateOnly, bound.value, dateZone)
		if err != nil {
			return from, to, fmt.Errorf("%w: use YYYY-MM-DD for date filters", ErrInvalidQuery)
		}
		*bound.date = date
	}
	if !from.IsZero() && !to.IsZero() && !to.After(from) {
		return from, to, fmt.Errorf("%w: date_to must follow date_from", ErrInvalidQuery)
	}
	return from, to, nil
}

func (in SearchInput) CursorKey() (Cursor, error) {
	var cursor Cursor
	if in.Cursor == "" {
		return cursor, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(in.Cursor)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == "" || cursor.Started.IsZero() {
		return cursor, fmt.Errorf("%w: invalid cursor", ErrInvalidQuery)
	}
	return cursor, nil
}

func (in SeriesInput) Validate() error {
	if err := in.ActivityInput.Validate(); err != nil {
		return err
	}
	if in.Axis != "" && in.Axis != "elapsed_s" && in.Axis != "distance_m" ||
		!trainingBounds(in.From, in.To) || in.Step < 0 || in.Offset < 0 || in.Offset > math.MaxInt-SeriesPageSize {
		return fmt.Errorf("%w: invalid series range, axis, step, or offset", ErrInvalidQuery)
	}
	return nil
}

func (cursor Cursor) Encode() (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
