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
		return false, queueOriginalCleanup(tx, unreferencedOriginals(tx))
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
	return queueOriginalCleanup(tx, unreferencedOriginals(tx).Where(map[string]any{"id": originals}))
}

func unreferencedOriginals(tx *gorm.DB) *gorm.DB {
	sources := (relaySourceRow{}).TableName()
	originalID := clause.Column{Table: clause.CurrentTable, Name: "id"}
	sourceOriginal := clause.Column{Table: sources, Name: "original_id"}
	return tx.Model(&relayOriginalRow{}).Clauses(
		clause.Select{Columns: []clause.Column{originalID, {Table: clause.CurrentTable, Name: "object_key"}}},
		clause.From{Joins: []clause.Join{{
			Type:  clause.LeftJoin,
			Table: clause.Table{Name: sources},
			ON:    clause.Where{Exprs: []clause.Expression{clause.Eq{Column: sourceOriginal, Value: originalID}}},
		}}},
	).Where(clause.Eq{Column: sourceOriginal, Value: nil})
}

func queueOriginalCleanup(tx, candidates *gorm.DB) error {
	var unused []relayOriginalRow
	if err := candidates.Find(&unused).Error; err != nil {
		return err
	}
	now := time.Now()
	for batch := range slices.Chunk(unused, 100) {
		unusedIDs := make([]string, 0, len(batch))
		retired := make([]relayOriginalReplay, 0, len(batch))
		pending := make([]relayArchiveDeletion, 0, len(batch))
		for _, original := range batch {
			unusedIDs = append(unusedIDs, original.ID)
			retired = append(retired, relayOriginalReplay{ID: original.ID})
			pending = append(pending, relayArchiveDeletion{Key: original.Key, ReadyAt: now})
		}
		// Retain the checksum for replay detection and keep archive cleanup
		// durable in the same transaction that removes the download record.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&retired).Error; err != nil {
			return err
		}
		if err := tx.Create(&pending).Error; err != nil {
			return err
		}
		if err := tx.Where(map[string]any{"id": unusedIDs}).Delete(&relayOriginalRow{}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s postgresStore) removeUnusedOriginal(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var processed bool
	var removeErr error
	err := s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var job relayArchiveDeletion
		err := tx.Where(clause.Lte{Column: "ready_at", Value: time.Now()}).
			Order(clause.OrderByColumn{Column: clause.Column{Name: "ready_at"}}).Take(&job).Error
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
