package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	importPending = "pending"
	importDone    = "complete"
	importFailed  = "failed"
)

type importRequest struct {
	Source      string
	ContentType string
	Limit       int64
}

type enqueueImport func(context.Context, importRequest, []byte) (string, error)

type relayImportJob struct {
	ID             string    `gorm:"primaryKey;type:text" json:"id"`
	CreatedAt      time.Time `gorm:"index:relay_import_fifo,priority:2" json:"-"`
	ReadyAt        time.Time `json:"-"`
	State          string    `gorm:"index:relay_import_fifo,priority:1;not null" json:"state"`
	Message        string    `json:"message,omitempty"`
	Attempts       int       `json:"-"`
	Source         string    `json:"-"`
	ContentType    string    `json:"-"`
	Limit          int64     `json:"-"`
	ArchiveCursor  string    `json:"-"`
	ArchiveUpdated int       `json:"-"`
	ArchiveSkipped int       `json:"-"`
}

func (relayImportJob) TableName() string { return "relay_import_jobs" }

func (job relayImportJob) key() string { return "pending/" + job.ID }

type managedImports struct {
	store   postgresStore
	objects s3Archive
	logger  *slog.Logger
	wake    chan struct{}
}

func (q managedImports) enqueue(ctx context.Context, request importRequest, body []byte) (string, error) {
	job := relayImportJob{ID: rand.Text(), State: importPending, ReadyAt: time.Now(),
		Source: request.Source, ContentType: request.ContentType, Limit: request.Limit}
	if job.Source == archiveTCXBackfill {
		if err := q.store.enqueueArchiveBackfill(ctx, &job); err != nil {
			return "", err
		}
	} else {
		_, err := q.objects.client.PutObject(ctx, q.objects.bucket, job.key(), bytes.NewReader(body), int64(len(body)),
			minio.PutObjectOptions{ContentType: "application/octet-stream"})
		if err != nil {
			return "", err
		}
		if err := q.store.db.WithContext(ctx).Create(&job).Error; err != nil {
			// A connection failure after COMMIT can be ambiguous, so keep the staged payload.
			return "", err
		}
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return job.ID, nil
}

func (q managedImports) claim(ctx context.Context) (job relayImportJob, err error) {
	err = q.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var next relayImportJob
		err := tx.Where(clause.Eq{Column: "state", Value: importPending}).
			Order(clause.OrderBy{Expression: clause.Expr{
				SQL: "CASE WHEN source = ? THEN 1 ELSE 0 END, created_at, id", Vars: []any{archiveTCXBackfill},
			}}).Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Take(&next).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && next.ReadyAt.After(time.Now())) {
			return nil
		}
		if err != nil {
			return err
		}
		next.Attempts++
		next.ReadyAt = time.Now().Add(5 * time.Minute)
		if err := tx.Model(&next).Updates(map[string]any{
			"attempts": next.Attempts, "ready_at": next.ReadyAt,
		}).Error; err != nil {
			return err
		}
		job = next
		return nil
	})
	return job, err
}

func readStagedImport(obj io.ReadCloser, limit int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, obj, limit))
	var max *http.MaxBytesError
	if errors.As(err, &max) {
		return nil, errImportLimit
	}
	return body, err
}

func (q managedImports) process(ctx context.Context, job *relayImportJob) error {
	if job.Source == archiveTCXBackfill {
		return q.store.backfillArchivedTCX(ctx, job)
	}
	obj, err := q.objects.get(ctx, job.key())
	if err != nil {
		return err
	}
	defer obj.Close()
	body, err := readStagedImport(obj, job.Limit)
	if err != nil {
		return err
	}
	if job.Source == "health" {
		return q.store.ingestBody(ctx, body)
	}
	req := &http.Request{Header: http.Header{"Content-Type": {job.ContentType}}, Body: io.NopCloser(bytes.NewReader(body))}
	files, merges, err := readImport(nil, req, job.Limit)
	if err != nil {
		return errInvalidTCXImport
	}
	ready, _ := parseImportedTCX(files, job.Source)
	if len(ready) == 0 {
		return errInvalidTCXImport
	}
	return q.store.importFiles(ctx, job.Source, ready, merges)
}

func (q managedImports) runOne(ctx context.Context) bool {
	job, err := q.claim(ctx)
	if err != nil {
		q.logger.Error("could not claim upload", "error", err)
	}
	if err != nil || job.ID == "" {
		return false
	}
	started := time.Now()
	process, cancel := context.WithTimeout(ctx, 4*time.Minute)
	err = q.process(process, &job)
	cancel()

	state, message := importDone, ""
	readyAt := time.Now()
	switch {
	case errors.Is(err, errArchiveBackfillContinues):
		state = importPending
	case err == nil && job.Source == archiveTCXBackfill:
		message = fmt.Sprintf("Activity updates: %d. Unreadable or unsupported originals: %d.", job.ArchiveUpdated, job.ArchiveSkipped)
	case errors.Is(err, errInvalidWorkout):
		state, message = importFailed, "Expected a Health Auto Export Workouts JSON document."
	case errors.Is(err, errInvalidTCXImport), errors.Is(err, errImportLimit):
		state, message = importFailed, "The upload does not contain a valid TCX activity or exceeds the import limit."
	case errors.Is(err, errMergeConflict):
		state, message = importFailed, "The selected activity changed. Preview the import again."
	case err != nil:
		// The client already received 202. Keep the staged upload and retry
		// storage failures with capped backoff, however long the outage lasts.
		state = importPending
		backoff := time.Second << min(job.Attempts, 6)
		readyAt = readyAt.Add(min(backoff, time.Minute))
	}
	saveCtx := ctx
	if ctx.Err() != nil {
		// The work may be incomplete when the process stops. Let the replacement
		// worker reclaim it immediately after a graceful shutdown.
		var stop context.CancelFunc
		saveCtx, stop = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if err != nil {
			state, message, readyAt = importPending, "", time.Now()
		}
	}
	result := q.store.db.WithContext(saveCtx).Model(&job).Where(clause.Eq{Column: "attempts", Value: job.Attempts}).
		Updates(map[string]any{"state": state, "message": message, "ready_at": readyAt})
	if result.Error != nil {
		q.logger.Error("could not record upload result", "error", result.Error)
		return false
	}
	if result.RowsAffected != 1 {
		return false
	}
	if state == importPending {
		if errors.Is(err, errArchiveBackfillContinues) {
			return true
		}
		q.logger.Warn("background upload will retry", "job_id", job.ID, "source", job.Source,
			"attempt", job.Attempts, "retry_at", readyAt, "elapsed", time.Since(started), "error", err)
		return false
	}
	if job.Source != archiveTCXBackfill {
		if err := q.objects.client.RemoveObject(saveCtx, q.objects.bucket, job.key(), minio.RemoveObjectOptions{}); err != nil {
			q.logger.Warn("could not remove staged upload", "error", err)
		}
	}
	q.logger.Info("background upload processed", "source", job.Source,
		"state", state, "attempt", job.Attempts, "elapsed", time.Since(started), "error", err)
	return true
}

func runImportWorker(ctx context.Context, wake <-chan struct{}, work func(context.Context) bool) {
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		for ctx.Err() == nil && work(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		case <-wake:
		}
	}
}
