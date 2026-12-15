package relay

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

type diskImports struct {
	directory string
	store     *store
	logger    *slog.Logger
	wake      chan struct{}
}

func (q diskImports) enqueue(_ context.Context, _ importRequest, body []byte) (string, error) {
	id := fmt.Sprintf("%020d-%s", time.Now().UnixNano(), rand.Text())
	if err := archiveUpload(q.directory, id+".json", body); err != nil {
		return "", err
	}
	if err := syncDirectory(q.directory); err != nil {
		return "", err
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return id, nil
}

func (q diskImports) runOne(ctx context.Context) bool {
	entries, err := os.ReadDir(q.directory)
	if err != nil {
		q.logger.Error("could not list pending uploads", "error", err)
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		started := time.Now()
		file := filepath.Join(q.directory, entry.Name())
		body, err := os.ReadFile(file)
		if err != nil {
			q.logger.Error("could not read staged upload", "error", err)
			return false
		}
		if err = q.store.ingestBody(ctx, body); err != nil && !errors.Is(err, errInvalidWorkout) {
			q.logger.Error("could not process staged upload", "error", err)
			return false
		}
		if removeErr := os.Remove(file); removeErr != nil {
			q.logger.Error("could not remove staged upload", "error", removeErr)
			return false
		}
		if syncErr := syncDirectory(q.directory); syncErr != nil {
			q.logger.Error("could not sync the upload queue", "error", syncErr)
		}
		q.logger.Info("background upload processed", "elapsed", time.Since(started), "error", err)
		return true
	}
	return false
}
