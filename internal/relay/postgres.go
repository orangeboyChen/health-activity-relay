package relay

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errNotFound = errors.New("activity or original file not found")
var errMergeConflict = errors.New("merge target is no longer a matching activity")
var errDeletedActivity = errors.New("activity is pending deletion")

type objectArchive interface {
	put(context.Context, string, []byte) error
	get(context.Context, string) (io.ReadCloser, error)
	exists(context.Context, string) (bool, error)
	remove(context.Context, string) error
}

type postgresStore struct {
	db          *gorm.DB
	archive     objectArchive
	blogFeedKey []byte
	events      *workoutEvents
}

func archiveName(file original) relayOriginalRow {
	sum := sha256.Sum256(file.Data)
	id := hex.EncodeToString(sum[:])
	return relayOriginalRow{ID: id, Key: file.Type + "/" + id + ".gz", Name: saneName(file.Name, file.Type), Type: file.Type}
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

func (s postgresStore) storeOriginal(tx *gorm.DB, file original) (relayOriginalRow, error) {
	ctx := tx.Statement.Context
	object := archiveName(file)
	result := tx.Select("id").Take(&relayOriginalRow{}, clause.Eq{Column: "id", Value: object.ID})
	if result.Error == nil {
		exists, err := s.archive.exists(ctx, object.Key)
		if err != nil || exists {
			return object, err
		}
	} else if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return object, result.Error
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	// The destination is a bytes.Buffer, so writes and flushing cannot fail.
	_, _ = z.Write(file.Data)
	_ = z.Close()
	return object, s.archive.put(ctx, object.Key, buf.Bytes())
}

func (s postgresStore) ingestBody(ctx context.Context, body []byte) error {
	activities, err := parseWorkouts(body)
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

func activityOrder() clause.OrderBy {
	return clause.OrderBy{Columns: []clause.OrderByColumn{
		{Column: clause.Column{Name: "started"}, Desc: true},
		{Column: clause.Column{Name: "id"}},
	}}
}

func (row relayActivityRow) measurements() activityMeasurements {
	return activityMeasurements{distanceKM: row.MeasuredDistanceKM, durationSeconds: row.MeasuredDurationSeconds}
}

func (row relayActivityRow) feedStatus() feedStatus {
	if row.Hidden {
		return feedHidden
	}
	return classifyRecordForFeed(row.ID, row.Kind, row.Distance, row.Minutes, row.measurements())
}

func (s postgresStore) loadFeed(ctx context.Context) (feedSnapshot, error) {
	var snapshot feedSnapshot
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		snapshot, err = readFeed(tx)
		return err
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	return snapshot, err
}

func readFeed(tx *gorm.DB) (feedSnapshot, error) {
	var snapshot feedSnapshot
	var state relayStateRow
	items := []json.RawMessage{}
	if err := tx.Take(&state, relayStateID).Error; err != nil {
		return feedSnapshot{}, err
	}
	var rows []relayActivityRow
	if err := tx.Select("id", "kind", "distance", "minutes", "run_distance", "run_seconds", "hidden").
		Where(clause.Eq{Column: "deleted", Value: false}).Clauses(activityOrder()).Find(&rows).Error; err != nil {
		return feedSnapshot{}, err
	}
	ids := make([]string, 0, len(rows))
	adjusted := make(map[string][2]float64)
	for _, row := range rows {
		if snapshot.counts.include(row.feedStatus()) {
			ids = append(ids, row.ID)
			distance, minutes := feedMetrics(row.Kind, row.Distance, row.Minutes, row.measurements())
			if distance != row.Distance || minutes != row.Minutes {
				adjusted[row.ID] = [2]float64{distance, minutes}
			}
		}
	}
	// Read GPS payloads only for the eligible rows. The same snapshot keeps
	// the selected IDs, ordered output and update timestamp consistent.
	for batch := range slices.Chunk(ids, 1000) {
		var published []relayActivityRow
		if err := tx.Select("id", "data", "kind_override", "race_name", "race_url").Where(map[string]any{"id": batch}).
			Clauses(activityOrder()).Find(&published).Error; err != nil {
			return feedSnapshot{}, err
		}
		var owners []relaySourceRow
		if err := tx.Select("activity_id", "source").
			Where(map[string]any{"activity_id": batch}).
			Where(clause.Eq{Column: "source_id", Value: clause.Column{Name: "activity_id"}}).
			Find(&owners).Error; err != nil {
			return feedSnapshot{}, err
		}
		sources := make(map[string]string, len(owners))
		for _, owner := range owners {
			if sources[owner.ActivityID] == "" || owner.Source == "health" {
				sources[owner.ActivityID] = owner.Source
			}
		}
		for _, row := range published {
			data := json.RawMessage(row.Data)
			metrics, hasMetrics := adjusted[row.ID]
			source := sources[row.ID]
			if hasMetrics || row.KindOverride != "" || row.RaceName != "" || source != "" {
				item, err := activityJSON(row)
				if err != nil {
					return feedSnapshot{}, err
				}
				if _, present := item["source"]; !present && source != "" {
					item["source"], _ = json.Marshal(source)
				}
				if hasMetrics {
					item["distanceKm"], _ = json.Marshal(metrics[0])
					item["durationMinutes"], _ = json.Marshal(metrics[1])
				}
				if data, err = json.Marshal(item); err != nil {
					return feedSnapshot{}, err
				}
			}
			items = append(items, data)
		}
	}
	body, err := json.Marshal(struct {
		UpdatedAt  *time.Time        `json:"updatedAt"`
		Activities []json.RawMessage `json:"activities"`
	}{state.UpdatedAt, items})
	snapshot.body = body
	return snapshot, err
}

func (s postgresStore) importFiles(ctx context.Context, source string, files []importFile, merges map[string]string) error {
	// Imports and archive cleanup hold the same state lock. Reimporting the
	// same bytes can safely reclaim the key before the cleanup worker runs.
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var before []byte
		if source == "health" && len(s.blogFeedKey) != 0 {
			var err error
			before, err = s.readBlogFeed(tx)
			if err != nil {
				return false, err
			}
		}

		changed := false
		candidates := make(map[string]struct{}, len(files))
		for _, file := range files {
			object, err := s.storeOriginal(tx, file.original)
			if err != nil {
				return false, err
			}
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&object)
			if result.Error != nil {
				return false, result.Error
			}
			replaying := result.RowsAffected == 0
			if !replaying {
				if err := tx.Delete(&relayArchiveDeletion{Key: object.Key}).Error; err != nil {
					return false, err
				}
				replaying, err = originalWasRetired(tx, object.ID)
				if err != nil {
					return false, err
				}
				candidates[object.ID] = struct{}{}
			}
			for _, item := range file.Workouts {
				var created func(*gorm.DB, activity) error
				if s.events != nil && !replaying {
					created = s.events.enqueue
				}
				updated, err := applyImport(tx, item.sourceOr(source), object.ID, item, merges[item.Key], replaying, candidates, created)
				if err != nil {
					return false, err
				}
				changed = changed || updated
			}
		}
		if len(candidates) != 0 {
			ids := slices.Collect(maps.Keys(candidates))
			if err := queueOriginalCleanup(tx, unreferencedOriginals(tx).Where(map[string]any{"id": ids})); err != nil {
				return false, err
			}
		}
		if before != nil {
			after, err := s.readBlogFeed(tx)
			if err != nil {
				return false, err
			}
			if !bytes.Equal(before, after) {
				if err := queueBlogDeployment(tx); err != nil {
					return false, err
				}
			}
		}
		return changed, nil
	})
}

func (s postgresStore) readBlogFeed(tx *gorm.DB) ([]byte, error) {
	snapshot, err := readFeed(tx)
	if err != nil {
		return nil, err
	}
	return blogFeedJSON(snapshot.body, s.blogFeedKey)
}

func originalWasRetired(tx *gorm.DB, id string) (bool, error) {
	err := tx.Take(&relayOriginalReplay{ID: id}).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s postgresStore) write(ctx context.Context, change func(*gorm.DB) (bool, error)) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockRelayState(tx); err != nil {
			return err
		}
		changed, err := change(tx)
		if err != nil || !changed {
			return err
		}
		return tx.Model(&relayStateRow{ID: relayStateID}).Update("updated_at", time.Now().UTC()).Error
	})
}

func applyImport(tx *gorm.DB, source, object string, entry incoming, target string, replaying bool, candidates map[string]struct{}, created ...func(*gorm.DB, activity) error) (bool, error) {
	item := entry.Item
	var link relaySourceRow
	err := tx.Select("activity_id", "source", "source_id", "original_id").
		Where(&relaySourceRow{Source: source, SourceID: entry.Key}).Take(&link).Error
	switch {
	case err == nil:
		if link.OriginalID != object {
			candidates[link.OriginalID] = struct{}{}
		}
		if link.permitsTCXMetadataRefresh(item, object, replaying) ||
			(source == "health" && item.AscentMeters != nil && link.ActivityID != item.ID && (!replaying || link.OriginalID == object)) {
			return refreshImportMetadata(tx, link, item, object)
		}
		// A replay can backfill newly supported activities without overwriting
		// an existing activity with measurements from an older upload.
		if replaying || source == "tcx" {
			return false, nil
		}
		if link.ActivityID != item.ID {
			// A duplicate source may refresh its original file, but it does not own
			// the normalized activity it was linked to.
			return false, tx.Model(&link).Where(&relaySourceRow{Source: source, SourceID: entry.Key}).
				Update("original_id", object).Error
		}
		target = ""
	case !errors.Is(err, gorm.ErrRecordNotFound):
		return false, err
	}
	changed := false
	exact, findExact := findActivityAtStart(tx, item.Date)
	if findExact != nil && !errors.Is(findExact, gorm.ErrRecordNotFound) {
		return false, findExact
	}
	if findExact == nil && exact.ID != item.ID {
		if link.ActivityID != "" {
			return false, nil
		}
		if target != "" && target != exact.ID {
			return false, errMergeConflict
		}
		item.ID = exact.ID
	} else if target != "" {
		var match relayActivityRow
		err := mergeCandidates(tx, item).Select("id").Take(&match, clause.Eq{Column: "id", Value: target}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, errMergeConflict
		}
		if err != nil {
			return false, err
		}
		item.ID = target
	} else {
		changed, err = upsertActivity(tx, item, created...)
		if err != nil {
			return false, err
		}
	}
	link = relaySourceRow{Source: source, SourceID: entry.Key, ActivityID: item.ID, OriginalID: object}
	err = tx.Omit(clause.Associations).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "source"}, {Name: "source_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"original_id"}),
	}).Create(&link).Error
	if err != nil || item.ID == entry.Item.ID || !item.hasLinkableMetrics() {
		return changed, err
	}
	return persistImportMetadata(tx, item.ID, entry.Item)
}

func (link relaySourceRow) permitsTCXMetadataRefresh(item activity, object string, replaying bool) bool {
	if replaying && link.OriginalID != object {
		return false
	}
	switch link.Source {
	case "tcx":
		return link.OriginalID == object && item.hasLinkableMetrics()
	case "xiaomi", "zepp":
		return link.ActivityID == item.ID || item.hasLinkableMetrics()
	default:
		return false
	}
}

func (previous *activity) applyTCXMetadata(item activity) bool {
	name := previous.DeviceName
	if item.DeviceName != "" {
		name = item.DeviceName
	}
	if previous.Source == item.Source && previous.Kind == item.Kind &&
		previous.Title == item.Title && previous.DeviceName == name {
		return false
	}
	previous.Source, previous.Kind, previous.Title, previous.DeviceName = item.Source, item.Kind, item.Title, name
	return true
}

func (item activity) hasLinkableMetrics() bool {
	return item.AscentMeters != nil || (item.Source != "health" && len(item.BestEfforts) > 0)
}

func (previous *activity) applyImportMetadata(item activity, owner bool, kindOverride string) bool {
	changed := owner && (item.Source == "zepp" || item.Source == "xiaomi") && previous.applyTCXMetadata(item)
	return previous.applyDerivedMetrics(item, owner, kindOverride) || changed
}

func (previous *activity) applyDerivedMetrics(item activity, owner bool, kindOverride string) bool {
	if !item.hasLinkableMetrics() {
		return false
	}
	distanceTolerance, durationTolerance := activityMergeTolerance(item)
	if math.Abs(previous.DistanceKM-item.DistanceKM) > distanceTolerance ||
		math.Abs(previous.DurationMinutes-item.DurationMinutes) > durationTolerance {
		return false
	}
	changed := false
	kind := previous.Kind
	if kindOverride != "" {
		kind = kindOverride
	}
	canReplaceAscent := previous.AscentMeters == nil ||
		previous.AscentEstimated && (owner || !item.AscentEstimated)
	if item.AscentMeters != nil && (owner || kind == "hike") && canReplaceAscent {
		if previous.AscentMeters == nil || *item.AscentMeters != *previous.AscentMeters ||
			item.AscentEstimated != previous.AscentEstimated {
			previous.AscentMeters, previous.AscentEstimated = item.AscentMeters, item.AscentEstimated
			changed = true
		}
	}
	if (kind != "run" && previous.Kind != "run") || item.Source == "health" {
		return changed
	}
	for _, target := range runningEffortTargets {
		seconds := item.BestEfforts[target.key]
		existing := previous.BestEfforts[target.key]
		if target.distance <= previous.DistanceKM && seconds > 0 && existing != seconds && (owner || existing == 0) {
			if previous.BestEfforts == nil {
				previous.BestEfforts = make(map[string]int)
			}
			previous.BestEfforts[target.key] = seconds
			changed = true
		}
	}
	return changed
}

func persistImportMetadata(tx *gorm.DB, id string, item activity) (bool, error) {
	var row relayActivityRow
	if err := tx.Select("data", "run_distance", "run_seconds", "kind_override").Take(&row, clause.Eq{Column: "id", Value: id}).Error; err != nil {
		return false, err
	}
	var previous activity
	if err := json.Unmarshal(row.Data, &previous); err != nil {
		return false, err
	}
	previous.measurements = row.measurements()
	if !previous.applyImportMetadata(item, id == item.ID, row.KindOverride) {
		return false, nil
	}
	return upsertActivity(tx, previous)
}

func refreshImportMetadata(tx *gorm.DB, link relaySourceRow, item activity, object string) (bool, error) {
	changed, err := persistImportMetadata(tx, link.ActivityID, item)
	if err != nil || object == link.OriginalID {
		return changed, err
	}
	err = tx.Model(&link).Where(&relaySourceRow{Source: link.Source, SourceID: link.SourceID}).
		Update("original_id", object).Error
	return changed, err
}

func upsertActivity(tx *gorm.DB, item activity, created ...func(*gorm.DB, activity) error) (bool, error) {
	var existing relayActivityRow
	current := map[string]activity{}
	err := tx.Select("data", "kind", "kind_override", "distance", "minutes", "run_distance", "run_seconds", "deleted", "hidden").
		Take(&existing, clause.Eq{Column: "id", Value: item.ID}).Error
	if err == nil {
		var before activity
		if err := json.Unmarshal(existing.Data, &before); err != nil {
			return false, err
		}
		before.measurements = existing.measurements()
		current[item.ID] = before
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, err
	}
	isNew := errors.Is(err, gorm.ErrRecordNotFound)
	updates, changed := changedActivities(current, []activity{item})
	if len(updates) == 0 {
		return false, nil
	}
	item = updates[item.ID]
	data, err := json.Marshal(item)
	if err != nil {
		return false, err
	}
	kind := item.Kind
	if existing.KindOverride != "" {
		kind = existing.KindOverride
	}
	row := relayActivityRow{
		ID: item.ID, Data: data, Started: activityStartKey(item.Date), Kind: kind, Distance: item.DistanceKM,
		Minutes: item.DurationMinutes, MeasuredDistanceKM: item.measurements.distanceKM,
		MeasuredDurationSeconds: item.measurements.durationSeconds,
	}
	if existing.KindOverride != "" {
		changed = existing.feedStatus() == feedIncluded || row.feedStatus() == feedIncluded
	}
	err = tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"data", "started", "kind", "distance", "minutes", "run_distance", "run_seconds"}),
	}).Create(&row).Error
	if err == nil && isNew && len(created) != 0 && created[0] != nil {
		err = created[0](tx, item)
	}
	return changed && !existing.Deleted && !existing.Hidden, err
}

type candidate struct {
	ID       string    `json:"id"`
	Date     time.Time `json:"date" gorm:"column:started"`
	Distance float64   `json:"distanceKm"`
	Minutes  float64   `json:"minutes"`
}

func findActivityAtStart(db *gorm.DB, started time.Time) (candidate, error) {
	var match candidate
	err := db.Model(&relayActivityRow{}).Select("id", "started", "distance", "minutes").
		Take(&match, clause.Eq{Column: "started", Value: activityStartKey(started)}).Error
	return match, err
}

type previewItem struct {
	Key            string      `json:"key"`
	Name           string      `json:"name"`
	Item           activity    `json:"activity"`
	Duplicate      bool        `json:"duplicate"`
	MetadataUpdate bool        `json:"metadataUpdate,omitempty"`
	Matches        []candidate `json:"matches"`
	SameStart      *candidate  `json:"sameStart,omitempty"`
}

func (s postgresStore) preview(ctx context.Context, files []importFile) ([]previewItem, error) {
	db := s.db.WithContext(ctx)
	out := []previewItem{}
	seen := make(map[string]bool)
	for _, file := range files {
		originalID := archiveName(file.original).ID
		for _, entry := range file.Workouts {
			item := entry.Item
			item.Route = nil
			preview := previewItem{Key: entry.Key, Name: file.Name, Item: item, Duplicate: seen[entry.Key]}
			if !preview.Duplicate {
				var link relaySourceRow
				err := db.Select("activity_id", "source", "original_id").
					Where(&relaySourceRow{Source: entry.sourceOr("tcx"), SourceID: entry.Key}).Take(&link).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, err
				}
				preview.Duplicate = err == nil
				if preview.Duplicate && link.permitsTCXMetadataRefresh(item, originalID, false) {
					preview.MetadataUpdate, err = previewTCXMetadata(db, link, item, originalID)
					if err != nil {
						return nil, err
					}
				}
			}
			seen[entry.Key] = true
			if !preview.Duplicate {
				exact, err := findActivityAtStart(db, item.Date)
				if err == nil {
					preview.SameStart = &exact
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, err
				}
			}
			if !preview.Duplicate && preview.SameStart == nil {
				if err := mergeCandidates(db, item).Select("id", "started", "distance", "minutes").Find(&preview.Matches).Error; err != nil {
					return nil, err
				}
				slices.SortFunc(preview.Matches, func(a, b candidate) int {
					if n := cmp.Compare(a.Date.Sub(item.Date).Abs(), b.Date.Sub(item.Date).Abs()); n != 0 {
						return n
					}
					return cmp.Compare(a.ID, b.ID)
				})
				preview.Matches = preview.Matches[:min(5, len(preview.Matches))]
				if len(preview.Matches) == 0 {
					preview.Matches = nil
				}
			}
			out = append(out, preview)
		}
	}
	return out, nil
}

func previewTCXMetadata(db *gorm.DB, link relaySourceRow, item activity, object string) (bool, error) {
	// A previously archived version must not overwrite newer metadata.
	if link.OriginalID != object {
		var archived relayOriginalRow
		err := db.Select("id").Take(&archived, clause.Eq{Column: "id", Value: object}).Error
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
		retired, err := originalWasRetired(db, object)
		if err != nil || retired {
			return false, err
		}
	}
	var row relayActivityRow
	if err := db.Select("data", "kind_override").Take(&row, clause.Eq{Column: "id", Value: link.ActivityID}).Error; err != nil {
		return false, err
	}
	var previous activity
	if err := json.Unmarshal(row.Data, &previous); err != nil {
		return false, err
	}
	return previous.applyImportMetadata(item, link.ActivityID == item.ID, row.KindOverride), nil
}

func activityMergeTolerance(item activity) (distance, minutes float64) {
	return math.Max(0.2, item.DistanceKM*0.1), math.Max(2, item.DurationMinutes*0.1)
}

func mergeCandidates(db *gorm.DB, item activity) *gorm.DB {
	distance, minutes := activityMergeTolerance(item)
	return db.Model(&relayActivityRow{}).Where(
		clause.Eq{Column: "deleted", Value: false},
		clause.Eq{Column: "kind", Value: item.Kind},
		clause.Gte{Column: "started", Value: item.Date.Add(-5 * time.Minute)},
		clause.Lte{Column: "started", Value: item.Date.Add(5 * time.Minute)},
		clause.Gte{Column: "distance", Value: item.DistanceKM - distance},
		clause.Lte{Column: "distance", Value: item.DistanceKM + distance},
		clause.Gte{Column: "minutes", Value: item.DurationMinutes - minutes},
		clause.Lte{Column: "minutes", Value: item.DurationMinutes + minutes},
	)
}

func (s postgresStore) setActivityHidden(ctx context.Context, id string, hidden bool) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var row relayActivityRow
		err := tx.Select("id", "kind", "distance", "minutes", "run_distance", "run_seconds", "deleted", "hidden").
			Take(&row, clause.Eq{Column: "id", Value: id}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, errNotFound
		}
		if err != nil {
			return false, err
		}
		if row.Deleted {
			return false, errDeletedActivity
		}
		if row.Hidden == hidden {
			return false, nil
		}
		wasPublished := row.feedStatus() == feedIncluded
		row.Hidden = hidden
		changed := wasPublished != (row.feedStatus() == feedIncluded)
		return changed, tx.Model(&row).Update("hidden", hidden).Error
	})
}

func (s postgresStore) download(ctx context.Context, id string) (relayOriginalRow, io.ReadCloser, error) {
	var file relayOriginalRow
	err := s.db.WithContext(ctx).Take(&file, clause.Eq{Column: "id", Value: id}).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return file, nil, errNotFound
	}
	if err != nil {
		return file, nil, err
	}
	body, err := s.openArchivedOriginal(ctx, file.Key)
	return file, body, err
}

func (s postgresStore) openArchivedOriginal(ctx context.Context, key string) (io.ReadCloser, error) {
	reader, err := s.archive.get(ctx, key)
	if err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(reader)
	if err != nil {
		reader.Close()
		return nil, fmt.Errorf("open archived original: %w", err)
	}
	return &joinedReader{Reader: z, closers: []io.Closer{z, reader}}, nil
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
