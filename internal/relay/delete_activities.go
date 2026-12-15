package relay

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type relayArchiveDeletion struct {
	Key     string    `gorm:"column:object_key;type:text;primaryKey"`
	ReadyAt time.Time `gorm:"not null;index"`
}

func (relayArchiveDeletion) TableName() string { return "relay_archive_deletions" }

func (s postgresStore) purgeDeletedActivities(ctx context.Context) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var ids []string
		if err := tx.Model(&relayActivityRow{}).Where(clause.Eq{Column: "deleted", Value: true}).
			Pluck("id", &ids).Error; err != nil {
			return false, err
		}
		for batch := range slices.Chunk(ids, 100) {
			if err := removeActivityRows(tx, batch); err != nil {
				return false, err
			}
		}
		// Legacy tombstones have already been excluded from the feed.
		return false, nil
	})
}

func (s postgresStore) deleteActivities(ctx context.Context, ids []string) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var rows []relayActivityRow
		err := tx.Select("id", "kind", "distance", "minutes", "run_distance", "run_seconds", "deleted", "hidden").
			Where(map[string]any{"id": ids}).Find(&rows).Error
		if err != nil {
			return false, err
		}
		if len(rows) != len(ids) {
			return false, errNotFound
		}
		for _, row := range rows {
			if !row.Deleted && row.feedStatus() == feedIncluded {
				return true, removeActivityRows(tx, ids)
			}
		}
		return false, removeActivityRows(tx, ids)
	})
}

func removeActivityRows(tx *gorm.DB, ids []string) error {
	var originals []string
	if err := tx.Model(&relaySourceRow{}).Where(map[string]any{"activity_id": ids}).
		Distinct("original_id").Pluck("original_id", &originals).Error; err != nil {
		return err
	}
	if err := tx.Where(map[string]any{"activity_id": ids}).Delete(&relaySourceRow{}).Error; err != nil {
		return err
	}
	if err := tx.Where(map[string]any{"id": ids}).Delete(&relayActivityRow{}).Error; err != nil {
		return err
	}
	if len(originals) == 0 {
		return nil
	}
	var unused []relayOriginalRow
	if err := tx.Where("id IN ? AND NOT EXISTS (SELECT 1 FROM relay_sources WHERE original_id = relay_originals.id)", originals).
		Find(&unused).Error; err != nil {
		return err
	}
	if len(unused) == 0 {
		return nil
	}
	unusedIDs := make([]string, 0, len(unused))
	pending := make([]relayArchiveDeletion, 0, len(unused))
	now := time.Now()
	for _, original := range unused {
		unusedIDs = append(unusedIDs, original.ID)
		pending = append(pending, relayArchiveDeletion{Key: original.Key, ReadyAt: now})
	}
	// Save the cleanup work in the same transaction as the row deletion.
	// A restart or storage outage cannot lose the list of files to remove.
	if err := tx.Create(&pending).Error; err != nil {
		return err
	}
	return tx.Where(map[string]any{"id": unusedIDs}).Delete(&relayOriginalRow{}).Error
}

func (s postgresStore) removeUnusedOriginal(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var processed bool
	var removeErr error
	err := s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var job relayArchiveDeletion
		err := tx.Where("ready_at <= ?", time.Now()).Order("ready_at").Take(&job).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		processed = true
		removeErr = s.archive.remove(ctx, job.Key)
		if removeErr != nil {
			// Other files can still be cleaned up while this one is retried.
			return false, tx.Model(&job).Update("ready_at", time.Now().Add(time.Minute)).Error
		}
		return false, tx.Delete(&job).Error
	})
	return processed && err == nil, errors.Join(err, removeErr)
}
