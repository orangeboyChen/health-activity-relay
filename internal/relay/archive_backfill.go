package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	archiveTCXBackfill = "tcx-archive-backfill"
	archiveBatchSize   = 16
)

var errArchiveBackfillContinues = errors.New("archive backfill has another batch")

func (s postgresStore) enqueueArchiveBackfill(ctx context.Context, job *relayImportJob) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var pending relayImportJob
		err := tx.Where("source = ? AND state = ?", archiveTCXBackfill, importPending).Take(&pending).Error
		if err == nil {
			*job = pending
			return false, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
		return false, tx.Create(job).Error
	})
}

type archivedTCXLink struct {
	Source, SourceID, ActivityID, KindOverride string
}

func archivedTCXLinks(db *gorm.DB) *gorm.DB {
	return db.Table("relay_sources AS link").
		Joins("JOIN relay_activities AS activity ON activity.id = link.activity_id").
		Where("link.source IN ? AND activity.kind IN ? AND NOT activity.deleted",
			[]string{"tcx", "zepp", "xiaomi"}, []string{"run", "hike"})
}

func archivedTCXActivityLinks(db *gorm.DB, originalID string) ([]archivedTCXLink, error) {
	var links []archivedTCXLink
	err := archivedTCXLinks(db).Select("link.source, link.source_id, link.activity_id, activity.kind_override").
		Where("link.original_id = ?", originalID).Order("link.source, link.source_id").Find(&links).Error
	return links, err
}

func (s postgresStore) backfillArchivedTCX(ctx context.Context, job *relayImportJob) error {
	db := s.db.WithContext(ctx)
	linked := archivedTCXLinks(db).Select("1").Where("link.original_id = relay_originals.id")
	var files []relayOriginalRow
	if err := db.Where("type = ? AND id > ? AND EXISTS (?)", "tcx", job.ArchiveCursor, linked).
		Order("id").Limit(archiveBatchSize + 1).Find(&files).Error; err != nil {
		return err
	}
	for _, file := range files[:min(archiveBatchSize, len(files))] {
		if err := s.backfillArchivedOriginal(ctx, job, file); err != nil {
			return err
		}
	}
	if len(files) > archiveBatchSize {
		return errArchiveBackfillContinues
	}
	return nil
}

func (s postgresStore) readArchivedTCX(ctx context.Context, file relayOriginalRow, limit int64) (original, error) {
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reader, err := s.openArchivedOriginal(readCtx, file.Key)
	if err != nil {
		return original{}, err
	}
	defer reader.Close()
	data, err := readStagedImport(reader, limit)
	if err != nil {
		return original{}, err
	}
	source := original{Name: file.Name, Type: file.Type, Data: data}
	if archiveName(source).ID != file.ID {
		return original{}, errors.New("archived TCX checksum mismatch")
	}
	return source, nil
}

func (s postgresStore) backfillArchivedOriginal(ctx context.Context, job *relayImportJob, file relayOriginalRow) error {
	links, err := archivedTCXActivityLinks(s.db.WithContext(ctx), file.ID)
	if err != nil {
		return err
	}
	items, failed := map[archivedTCXLink]activity{}, false
	if len(links) > 0 {
		source, readErr := s.readArchivedTCX(ctx, file, job.Limit)
		if readErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed = true
		} else {
			items, failed = archivedTCXWorkouts(source, links)
		}
	}
	updated, skipped := 0, 0
	err = s.write(ctx, func(tx *gorm.DB) (bool, error) {
		// Snapshot the current links under the write lock after reading S3.
		// The selected source must still point at this original and activity.
		current, err := archivedTCXActivityLinks(tx, file.ID)
		if err != nil {
			return false, err
		}
		published := false
		for _, link := range current {
			item, ok := items[link]
			if !ok {
				continue
			}
			saved, visible, err := backfillTCXMetrics(tx, link.ActivityID, item)
			if err != nil {
				return false, err
			}
			if saved {
				updated++
				published = published || visible
			}
		}
		if failed && len(current) > 0 {
			skipped = 1
		}
		result := tx.Model(&relayImportJob{ID: job.ID}).Where("attempts = ? AND state = ?", job.Attempts, importPending).
			Updates(map[string]any{
				"archive_cursor":  file.ID,
				"archive_updated": job.ArchiveUpdated + updated,
				"archive_skipped": job.ArchiveSkipped + skipped,
			})
		if result.Error != nil {
			return false, result.Error
		}
		if result.RowsAffected != 1 {
			return false, errors.New("archive backfill job changed")
		}
		return published, nil
	})
	if err == nil {
		job.ArchiveCursor = file.ID
		job.ArchiveUpdated += updated
		job.ArchiveSkipped += skipped
	}
	return err
}

func archivedTCXWorkouts(original original, links []archivedTCXLink) (map[archivedTCXLink]activity, bool) {
	bySource := make(map[string]map[string]archivedTCXLink)
	for _, link := range links {
		if bySource[link.Source] == nil {
			bySource[link.Source] = make(map[string]archivedTCXLink)
		}
		bySource[link.Source][link.SourceID] = link
	}
	items, failed := map[archivedTCXLink]activity{}, false
	for source, sourceLinks := range bySource {
		kinds := make(map[string]string, len(sourceLinks))
		for id, link := range sourceLinks {
			kinds[id] = link.KindOverride
		}
		parsed, err := parseLinkedTCX(original, source, kinds)
		if err != nil {
			failed = true
			continue
		}
		for _, entry := range parsed.Workouts {
			if link, ok := sourceLinks[entry.Key]; ok && entry.Source == source {
				items[link] = entry.Item
			}
		}
	}
	return items, failed || len(links) != len(items)
}

func backfillTCXMetrics(tx *gorm.DB, id string, item activity) (saved, published bool, err error) {
	var row relayActivityRow
	if err := tx.Take(&row, clause.Eq{Column: "id", Value: id}).Error; err != nil {
		return false, false, err
	}
	var previous activity
	if err := json.Unmarshal(row.Data, &previous); err != nil {
		return false, false, err
	}
	if row.Kind != "run" {
		item.BestEfforts = nil
	}
	if row.Kind != "hike" {
		item.AscentMeters = nil
	}
	if !previous.applyDerivedMetrics(item, false, row.KindOverride) {
		return false, false, nil
	}
	data, err := json.Marshal(previous)
	if err != nil {
		return false, false, err
	}
	err = tx.Model(&row).Update("data", data).Error
	return err == nil, err == nil && row.feedStatus() == feedIncluded, err
}
