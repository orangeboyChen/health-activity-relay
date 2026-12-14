package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
	"time"
)

const schema = `
CREATE TABLE IF NOT EXISTS relay_state (
  id integer PRIMARY KEY CHECK (id = 1),
  updated_at timestamptz
);
INSERT INTO relay_state(id) VALUES (1) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS relay_activities (
  id text PRIMARY KEY,
  data jsonb NOT NULL,
  started timestamptz NOT NULL,
  kind text NOT NULL,
  distance double precision NOT NULL,
  minutes double precision NOT NULL,
  run_distance double precision NOT NULL,
  run_seconds double precision NOT NULL,
  deleted boolean NOT NULL DEFAULT false
);
CREATE INDEX IF NOT EXISTS relay_activity_started ON relay_activities(started);
CREATE TABLE IF NOT EXISTS relay_originals (
  id text PRIMARY KEY, object_key text NOT NULL, name text NOT NULL, type text NOT NULL
);
CREATE TABLE IF NOT EXISTS relay_sources (
  source text NOT NULL, source_id text NOT NULL,
  activity_id text NOT NULL REFERENCES relay_activities(id),
  original_id text NOT NULL REFERENCES relay_originals(id),
  PRIMARY KEY(source, source_id)
);
CREATE TABLE IF NOT EXISTS relay_passkeys (
  id bytea PRIMARY KEY, credential jsonb NOT NULL
);`

var errNotFound = errors.New("activity or original file not found")
var errMergeConflict = errors.New("merge target is no longer a matching activity")

type objectArchive interface {
	put(context.Context, string, []byte) error
	get(context.Context, string) (io.ReadCloser, error)
}

type postgresStore struct {
	db      *sql.DB
	archive objectArchive
}

type archivedFile struct {
	ID   string
	Key  string
	Name string
	Type string
}

func archiveName(file original) archivedFile {
	sum := sha256.Sum256(file.Data)
	id := hex.EncodeToString(sum[:])
	return archivedFile{ID: id, Key: file.Type + "/" + id + ".gz", Name: saneName(file.Name, file.Type), Type: file.Type}
}

func saneName(name, extension string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	if name == "." || name == "/" || len(name) > 180 || name == "" {
		return "activity." + extension
	}
	return name
}

func (s postgresStore) storeOriginal(ctx context.Context, file original) (archivedFile, error) {
	object := archiveName(file)
	var known bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM relay_originals WHERE id=$1)", object.ID).Scan(&known); err != nil {
		return object, err
	}
	if known {
		return object, nil
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	// The destination is a bytes.Buffer, so writes and flushing cannot fail.
	_, _ = z.Write(file.Data)
	_ = z.Close()
	return object, s.archive.put(ctx, object.Key, buf.Bytes())
}

func (s postgresStore) ingestBody(ctx context.Context, body []byte) error {
	activities, err := parseWorkoutRange(body, 0)
	if err != nil {
		return errInvalidWorkout
	}
	if len(activities) == 0 {
		return nil
	}
	file := importFile{original: original{Name: "health-auto-export.json", Type: "json", Data: body}}
	for _, item := range activities {
		file.Workouts = append(file.Workouts, incoming{Item: item, Key: item.ID})
	}
	return s.importFiles(ctx, "health", []importFile{file}, nil)
}

func (s postgresStore) loadFeed(ctx context.Context) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT jsonb_build_object('updatedAt', updated_at,
		'activities', COALESCE((SELECT jsonb_agg(data ORDER BY started DESC,id) FROM relay_activities WHERE NOT deleted),'[]'::jsonb))
		FROM relay_state WHERE id=1`).Scan(&data)
	return data, err
}

func (s postgresStore) importFiles(ctx context.Context, source string, files []importFile, merges map[string]string) error {
	objects := make([]archivedFile, 0, len(files))
	for _, file := range files {
		object, err := s.storeOriginal(ctx, file.original)
		if err != nil {
			return err
		}
		objects = append(objects, object)
	}
	return s.write(ctx, func(tx *sql.Tx) (bool, error) {
		changed := false
		for index, file := range files {
			object := objects[index]
			result, err := tx.ExecContext(ctx, `INSERT INTO relay_originals(id,object_key,name,type)
				VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, object.ID, object.Key, object.Name, object.Type)
			if err != nil {
				return false, err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				continue
			}
			for _, item := range file.Workouts {
				updated, err := applyImport(ctx, tx, source, object.ID, item, merges[item.Key])
				if err != nil {
					return false, err
				}
				changed = changed || updated
			}
		}
		return changed, nil
	})
}

func (s postgresStore) write(ctx context.Context, change func(*sql.Tx) (bool, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM relay_state WHERE id=1 FOR UPDATE"); err != nil {
		return err
	}
	changed, err := change(tx)
	if err != nil {
		return err
	}
	if changed {
		if _, err = tx.ExecContext(ctx, "UPDATE relay_state SET updated_at=clock_timestamp() WHERE id=1"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func applyImport(ctx context.Context, tx *sql.Tx, source, object string, entry incoming, target string) (bool, error) {
	item := entry.Item
	var mapped string
	err := tx.QueryRowContext(ctx, "SELECT activity_id FROM relay_sources WHERE source=$1 AND source_id=$2", source, entry.Key).Scan(&mapped)
	switch {
	case err == nil:
		if source == "tcx" {
			return false, nil
		}
		item.ID = mapped
		target = ""
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	changed := false
	if target != "" {
		eligible, err := eligibleMerge(ctx, tx, item, target)
		if err != nil {
			return false, err
		}
		if !eligible {
			return false, errMergeConflict
		}
		item.ID = target
	} else {
		var err error
		changed, err = upsertActivity(ctx, tx, item)
		if err != nil {
			return false, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_sources(source,source_id,activity_id,original_id) VALUES($1,$2,$3,$4)
		ON CONFLICT(source,source_id) DO UPDATE SET original_id=EXCLUDED.original_id`, source, entry.Key, item.ID, object)
	return changed, err
}

func upsertActivity(ctx context.Context, tx *sql.Tx, item activity) (bool, error) {
	var before activity
	var data []byte
	var deleted bool
	err := tx.QueryRowContext(ctx, "SELECT data,run_distance,run_seconds,deleted FROM relay_activities WHERE id=$1", item.ID).
		Scan(&data, &before.runSource.distanceKM, &before.runSource.durationSeconds, &deleted)
	if err == nil {
		if err := json.Unmarshal(data, &before); err != nil {
			return false, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	current := map[string]activity{}
	if len(data) > 0 {
		current[item.ID] = before
	}
	updates, changed := changedActivities(current, []activity{item})
	if len(updates) == 0 {
		return false, nil
	}
	item = updates[item.ID]
	data, err = json.Marshal(item)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_activities(id,data,started,kind,distance,minutes,run_distance,run_seconds)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (id) DO UPDATE SET data=EXCLUDED.data,
		started=EXCLUDED.started,kind=EXCLUDED.kind,distance=EXCLUDED.distance,minutes=EXCLUDED.minutes,
		run_distance=EXCLUDED.run_distance,run_seconds=EXCLUDED.run_seconds`, item.ID, data, item.Date, item.Kind,
		item.DistanceKM, item.DurationMinutes, item.runSource.distanceKM, item.runSource.durationSeconds)
	return changed && !deleted, err
}

type candidate struct {
	ID       string    `json:"id"`
	Date     time.Time `json:"date"`
	Distance float64   `json:"distanceKm"`
	Minutes  float64   `json:"durationMinutes"`
}

type previewItem struct {
	Key       string      `json:"key"`
	Name      string      `json:"name"`
	Item      activity    `json:"activity"`
	Duplicate bool        `json:"duplicate"`
	Matches   []candidate `json:"matches"`
}

func (s postgresStore) preview(ctx context.Context, files []importFile) ([]previewItem, error) {
	out := []previewItem{}
	seen := make(map[string]bool)
	for _, file := range files {
		for _, entry := range file.Workouts {
			item := entry.Item
			item.Route = nil
			preview := previewItem{Key: entry.Key, Name: file.Name, Item: item, Duplicate: seen[entry.Key]}
			if !preview.Duplicate {
				if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relay_sources WHERE source='tcx' AND source_id=$1)`, entry.Key).Scan(&preview.Duplicate); err != nil {
					return nil, err
				}
			}
			seen[entry.Key] = true
			if !preview.Duplicate {
				rows, err := s.db.QueryContext(ctx, "SELECT id,started,distance,minutes FROM relay_activities WHERE "+mergeFilter+" ORDER BY abs(extract(epoch from started-$2::timestamptz)) LIMIT 5", mergeArguments(item)...)
				if err != nil {
					return nil, err
				}
				for rows.Next() {
					var result candidate
					if err := rows.Scan(&result.ID, &result.Date, &result.Distance, &result.Minutes); err != nil {
						rows.Close()
						return nil, err
					}
					preview.Matches = append(preview.Matches, result)
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return nil, err
				}
			}
			out = append(out, preview)
		}
	}
	return out, nil
}

const mergeFilter = `NOT deleted AND kind=$1 AND started BETWEEN $2::timestamptz - interval '5 minutes' AND $2::timestamptz + interval '5 minutes'
	AND abs(distance-$3)<=$4 AND abs(minutes-$5)<=$6`

func mergeArguments(item activity) []any {
	return []any{item.Kind, item.Date, item.DistanceKM, math.Max(0.2, item.DistanceKM*0.1), item.DurationMinutes, math.Max(2, item.DurationMinutes*0.1)}
}

func eligibleMerge(ctx context.Context, tx *sql.Tx, item activity, target string) (bool, error) {
	var eligible bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM relay_activities WHERE "+mergeFilter+" AND id=$7)",
		append(mergeArguments(item), target)...).Scan(&eligible)
	return eligible, err
}

func (s postgresStore) list(ctx context.Context) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg((a.data - 'route') ||
		jsonb_build_object('deleted',a.deleted,'sources',COALESCE((SELECT jsonb_agg(jsonb_build_object(
			'type',s.source,'file',s.original_id) ORDER BY s.source,s.source_id)
			FROM relay_sources s WHERE s.activity_id=a.id),'[]'::jsonb))
		ORDER BY a.started DESC,a.id),'[]'::jsonb) FROM relay_activities a`).Scan(&data)
	return data, err
}

func (s postgresStore) setDeleted(ctx context.Context, id string, deleted bool) error {
	return s.write(ctx, func(tx *sql.Tx) (bool, error) {
		var current bool
		err := tx.QueryRowContext(ctx, "SELECT deleted FROM relay_activities WHERE id=$1", id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return false, errNotFound
		}
		if err != nil || current == deleted {
			return false, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE relay_activities SET deleted=$2 WHERE id=$1", id, deleted)
		return err == nil, err
	})
}

func (s postgresStore) download(ctx context.Context, id string) (archivedFile, io.ReadCloser, error) {
	var file archivedFile
	err := s.db.QueryRowContext(ctx, "SELECT id,object_key,name,type FROM relay_originals WHERE id=$1", id).
		Scan(&file.ID, &file.Key, &file.Name, &file.Type)
	if errors.Is(err, sql.ErrNoRows) {
		return file, nil, errNotFound
	}
	if err != nil {
		return file, nil, err
	}
	reader, err := s.archive.get(ctx, file.Key)
	if err != nil {
		return file, nil, err
	}
	z, err := gzip.NewReader(reader)
	if err != nil {
		reader.Close()
		return file, nil, fmt.Errorf("open archived original: %w", err)
	}
	return file, &joinedReader{Reader: z, closers: []io.Closer{z, reader}}, nil
}

type joinedReader struct {
	io.Reader
	closers []io.Closer
}

func (r *joinedReader) Close() error {
	var err error
	for _, closer := range r.closers {
		err = errors.Join(err, closer.Close())
	}
	return err
}
