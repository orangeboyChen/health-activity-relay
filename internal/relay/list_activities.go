package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type activityList struct {
	status      string
	kind        string
	source      string
	zone        *time.Location
	from, until *time.Time
	page, limit int
}

func parseActivityList(values url.Values, zone *time.Location) (activityList, error) {
	f := activityList{status: values.Get("status"), kind: values.Get("kind"), source: values.Get("source"), zone: zone, page: 1, limit: 25}
	switch f.status {
	case "", "active":
		f.status = "active"
	case "deleted", "hidden", "all":
	default:
		return f, fmt.Errorf("invalid activity status")
	}
	switch f.source {
	case "", "health", "tcx", "zepp", "xiaomi":
	default:
		return f, fmt.Errorf("invalid activity source")
	}
	for _, parameter := range []struct {
		name    string
		target  *int
		maximum int
	}{{"page", &f.page, 1<<31 - 1}, {"limit", &f.limit, 100}} {
		if raw := values.Get(parameter.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > parameter.maximum {
				return f, fmt.Errorf("%s must be between 1 and %d", parameter.name, parameter.maximum)
			}
			*parameter.target = n
		}
	}
	if raw := values.Get("year"); raw != "" {
		year, err := strconv.Atoi(raw)
		if err != nil || year < 1 || year > 9999 {
			return f, fmt.Errorf("year must be between 1 and 9999")
		}
		end := time.Date(year+1, time.January, 1, 0, 0, 0, 0, zone)
		start := time.Date(year, time.January, 1, 0, 0, 0, 0, zone)
		f.from, f.until = &start, &end
	}
	return f, nil
}

type activityPage struct {
	Total int64                        `json:"total"`
	Page  int                          `json:"page"`
	Pages int                          `json:"pages"`
	Limit int                          `json:"limit"`
	Zone  string                       `json:"timeZone"`
	Kinds []string                     `json:"kinds"`
	Years []int                        `json:"years"`
	Items []map[string]json.RawMessage `json:"items"`
}

type activitySource struct {
	Type string `json:"type"`
	File string `json:"file"`
}

func (s postgresStore) list(ctx context.Context, f activityList) ([]byte, error) {
	page := activityPage{
		Limit: f.limit, Zone: f.zone.String(),
		Kinds: []string{}, Items: []map[string]json.RawMessage{},
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		scope := tx.Model(&relayActivityRow{})
		switch f.status {
		case "active", "hidden":
			scope = scope.Where(
				clause.Eq{Column: "deleted", Value: false},
				clause.Eq{Column: "hidden", Value: f.status == "hidden"},
			)
		case "deleted":
			scope = scope.Where(clause.Eq{Column: "deleted", Value: true})
		}
		scope = scope.Session(&gorm.Session{})
		if err := scope.Distinct("kind").Order(clause.OrderByColumn{Column: clause.Column{Name: "kind"}}).
			Pluck("kind", &page.Kinds).Error; err != nil {
			return err
		}
		years, err := activityYears(scope, f.zone)
		if err != nil {
			return err
		}
		page.Years = years

		matched := scope
		if f.source != "" {
			linked := tx.Model(&relaySourceRow{}).Select("activity_id").
				Where(clause.Eq{Column: "source", Value: f.source})
			matched = matched.Where(clause.Eq{Column: "id", Value: []any{linked}})
		}
		if f.kind != "" {
			matched = matched.Where(clause.Eq{Column: "kind", Value: f.kind})
		}
		if f.from != nil {
			matched = matched.Where(
				clause.Gte{Column: "started", Value: *f.from},
				clause.Lt{Column: "started", Value: *f.until},
			)
		}
		matched = matched.Session(&gorm.Session{})
		if err := matched.Count(&page.Total).Error; err != nil {
			return err
		}
		page.Pages = max(1, int((page.Total+int64(f.limit)-1)/int64(f.limit)))
		page.Page = min(f.page, page.Pages)
		if page.Total == 0 {
			return nil
		}

		var rows []relayActivityRow
		if err := matched.Select("id", "data", "deleted", "hidden", "kind_override", "race_name", "race_url").Clauses(activityOrder()).
			Limit(f.limit).Offset((page.Page - 1) * f.limit).Find(&rows).Error; err != nil {
			return err
		}
		page.Items, err = activityPageItems(tx, rows)
		return err
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	return json.Marshal(page)
}

func activityYears(scope *gorm.DB, zone *time.Location) ([]int, error) {
	// Seek the newest row before each year boundary without fetching every date.
	latest := scope.Select("started").Order(clause.OrderByColumn{Column: clause.Column{Name: "started"}, Desc: true}).
		Session(&gorm.Session{})
	query := latest
	years := []int{}
	for {
		var row relayActivityRow
		err := query.Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return years, nil
		}
		if err != nil {
			return nil, err
		}
		year := row.Started.In(zone).Year()
		years = append(years, year)
		boundary := time.Date(year, time.January, 1, 0, 0, 0, 0, zone)
		query = latest.Where(clause.Lt{Column: "started", Value: boundary})
	}
}

func activityPageItems(tx *gorm.DB, rows []relayActivityRow) ([]map[string]json.RawMessage, error) {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	var links []relaySourceRow
	err := tx.Select("activity_id", "source", "original_id").Where(map[string]any{"activity_id": ids}).
		Clauses(clause.OrderBy{Columns: []clause.OrderByColumn{
			{Column: clause.Column{Name: "activity_id"}},
			{Column: clause.Column{Name: "source"}},
			{Column: clause.Column{Name: "source_id"}},
		}}).Find(&links).Error
	if err != nil {
		return nil, err
	}
	sources := make(map[string][]activitySource, len(rows))
	for _, link := range links {
		sources[link.ActivityID] = append(sources[link.ActivityID], activitySource{Type: link.Source, File: link.OriginalID})
	}
	items := make([]map[string]json.RawMessage, len(rows))
	for i, row := range rows {
		item, err := activityJSON(row)
		if err != nil {
			return nil, err
		}
		item["hasRoute"] = json.RawMessage(strconv.FormatBool(hasActivityRoute(item["route"])))
		delete(item, "route")
		item["deleted"] = json.RawMessage(strconv.FormatBool(row.Deleted))
		item["hidden"] = json.RawMessage(strconv.FormatBool(row.Hidden))
		item["sources"], _ = json.Marshal(append([]activitySource{}, sources[row.ID]...))
		items[i] = item
	}
	return items, nil
}

func hasActivityRoute(raw json.RawMessage) bool {
	points := json.NewDecoder(bytes.NewReader(raw))
	start, err := points.Token()
	if err != nil || start != json.Delim('[') || !points.More() {
		return false
	}
	var first point
	return points.Decode(&first) == nil && points.More()
}
