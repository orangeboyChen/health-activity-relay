package relay

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type relayBlogDeployRequest struct {
	ID       int    `gorm:"primaryKey;autoIncrement:false"`
	Revision string `gorm:"not null"`
}

func (relayBlogDeployRequest) TableName() string { return "relay_blog_deploy_requests" }

const blogDeployRequestID = 1

// queueBlogDeployment is part of the import transaction so a committed feed
// change cannot be lost between publishing it and requesting its deployment.
func queueBlogDeployment(tx *gorm.DB) error {
	request := relayBlogDeployRequest{ID: blogDeployRequestID, Revision: rand.Text()}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"revision"}),
	}).Create(&request).Error
}

func dispatchPendingBlogDeployment(ctx context.Context, db *gorm.DB, blog *blogDeployment) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize automatic dispatch across workers without locking activity
		// writes while waiting for GitHub. Imports can replace the revision.
		const dispatchLock int64 = 0x52656c6179426c67 // "RelayBlg"
		var acquired bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", dispatchLock).Scan(&acquired).Error; err != nil || !acquired {
			return err
		}
		var request relayBlogDeployRequest
		err := tx.Take(&request, blogDeployRequestID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, dispatched, err := blog.findOrDispatch(ctx, true)
		if err != nil || !dispatched {
			return err
		}
		return tx.Where("revision = ?", request.Revision).Delete(&request).Error
	})
}

func runBlogDeployWorker(ctx context.Context, db *gorm.DB, blog *blogDeployment, logger *slog.Logger) {
	poll := time.NewTicker(15 * time.Second)
	defer poll.Stop()
	for ctx.Err() == nil {
		if err := dispatchPendingBlogDeployment(ctx, db, blog); err != nil && ctx.Err() == nil {
			logger.Warn("automatic blog deployment will retry", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}
