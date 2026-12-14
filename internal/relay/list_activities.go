package relay

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

type activityList struct {
	status      string
	kind        string
	zone        string
	from, until *time.Time
	page, limit int
}

func parseActivityList(values url.Values, zone *time.Location) (activityList, error) {
	f := activityList{status: values.Get("status"), kind: values.Get("kind"), zone: zone.String(), page: 1, limit: 25}
	switch f.status {
	case "", "active":
		f.status = "active"
	case "deleted", "all":
	default:
		return f, fmt.Errorf("invalid activity status")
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

func (s postgresStore) list(ctx context.Context, f activityList) ([]byte, error) {
	var data []byte
	// Page IDs first so we read routes and source links only for the returned rows.
	err := s.db.QueryRowContext(ctx, `WITH scoped AS (
		SELECT id, started, kind FROM relay_activities WHERE $1 = 'all' OR deleted = ($1 = 'deleted')
	), matched AS (
		SELECT id, started FROM scoped WHERE ($2 = '' OR kind = $2)
		AND ($3::timestamptz IS NULL OR (started >= $3 AND started < $4))
	), totals AS (
		SELECT count(*) AS total, greatest(1,(count(*)+$5::integer-1)/$5::integer) AS pages FROM matched
	), bounds AS (
		SELECT total,pages,least(pages,$6::integer) AS page FROM totals
	), page_ids AS (
		SELECT id, started FROM matched ORDER BY started DESC,id
		LIMIT $5::integer OFFSET (SELECT (page-1)*$5::integer FROM bounds)
	)
	SELECT jsonb_build_object(
		'total', total, 'page', page, 'pages', pages, 'limit', $5::integer, 'timeZone', $7::text,
		'kinds', coalesce((SELECT jsonb_agg(DISTINCT kind ORDER BY kind) FROM scoped),'[]'::jsonb),
		'years', coalesce((SELECT jsonb_agg(DISTINCT y ORDER BY y DESC) FROM (
			SELECT extract(year FROM started AT TIME ZONE $7::text)::integer AS y FROM scoped
		) AS available_years),'[]'::jsonb),
		'items', coalesce((SELECT jsonb_agg((a.data - 'route') ||
			jsonb_build_object('deleted',a.deleted,'sources',coalesce((SELECT jsonb_agg(jsonb_build_object(
				'type',source,'file',original_id) ORDER BY source,source_id)
				FROM relay_sources WHERE activity_id=a.id),'[]'::jsonb))
			ORDER BY p.started DESC,p.id) FROM page_ids p JOIN relay_activities a ON a.id=p.id),'[]'::jsonb)
	) FROM bounds`, f.status, f.kind, f.from, f.until, f.limit, f.page, f.zone).Scan(&data)
	return data, err
}
