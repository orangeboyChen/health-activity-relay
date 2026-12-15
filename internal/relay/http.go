package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// Config describes the HTTP receiver and its persistent upload directory.
type Config struct {
	DataDir      string
	IngestToken  string
	ReadToken    string
	MaxBodyBytes int64
}

// New recovers the last activity feed and returns the receiver's HTTP handler.
func New(config Config, logger *slog.Logger) (http.Handler, error) {
	return newFilesystem(nil, config, logger)
}

// NewWithWorker starts the durable filesystem upload worker for the service lifetime.
func NewWithWorker(ctx context.Context, config Config, logger *slog.Logger) (http.Handler, error) {
	return newFilesystem(ctx, config, logger)
}

func newFilesystem(ctx context.Context, config Config, logger *slog.Logger) (http.Handler, error) {
	if config.DataDir == "" {
		return nil, errors.New("a data directory is required")
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	store, err := openStore(config.DataDir)
	if err != nil {
		return nil, err
	}
	var enqueue enqueueImport
	if ctx != nil {
		queue := diskImports{directory: filepath.Join(config.DataDir, "pending"), store: store, logger: logger, wake: make(chan struct{}, 1)}
		if err := makeDirectory(queue.directory); err != nil {
			return nil, err
		}
		go runImportWorker(ctx, queue.wake, queue.runOne)
		enqueue = queue.enqueue
	}
	return relayMux(config, logger, store, enqueue), nil
}

func validateConfig(config Config) error {
	if config.MaxBodyBytes <= 0 {
		return errors.New("a positive upload size limit is required")
	}
	if !validToken(config.IngestToken) || !validToken(config.ReadToken) || config.IngestToken == config.ReadToken {
		return errors.New("distinct ingest and read tokens without whitespace are required")
	}
	return nil
}

type feedRepository interface {
	ingestBody(context.Context, []byte) error
	loadFeed(context.Context) (feedSnapshot, error)
}

func relayMux(config Config, logger *slog.Logger, source feedRepository, queues ...enqueueImport) *http.ServeMux {
	r := receiver{store: source, logger: logger, maxBodyBytes: config.MaxBodyBytes, activityIDKey: []byte(config.IngestToken)}
	if len(queues) != 0 {
		r.enqueue = queues[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ingest", authorize(config.IngestToken, r.ingest))
	mux.HandleFunc("GET /activities.json", authorize(config.ReadToken, r.activities))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func validToken(token string) bool {
	fields := strings.Fields(token)
	return len(fields) == 1 && fields[0] == token
}

func authorize(secret string, next http.HandlerFunc) http.HandlerFunc {
	expected := sha256.Sum256([]byte(secret))
	return func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		scheme, token, _ := strings.Cut(request.Header.Get("Authorization"), " ")
		actual := sha256.Sum256([]byte(token))
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		next(w, request)
	}
}

type receiver struct {
	store         feedRepository
	logger        *slog.Logger
	maxBodyBytes  int64
	activityIDKey []byte
	enqueue       enqueueImport
}

func (r receiver) ingest(w http.ResponseWriter, request *http.Request) {
	started := time.Now()
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, r.maxBodyBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "upload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "could not read upload", http.StatusBadRequest)
		return
	}
	if r.enqueue != nil {
		if _, err := workoutPayload(body); err != nil {
			http.Error(w, "expected a Health Auto Export Workouts JSON document", http.StatusBadRequest)
			return
		}
		if _, err := r.enqueue(request.Context(), importRequest{Source: "health", Limit: r.maxBodyBytes}, body); err != nil {
			r.logger.Error("could not stage workout upload", "error", err)
			http.Error(w, "could not save upload", http.StatusServiceUnavailable)
			return
		}
		r.logger.InfoContext(request.Context(), "workout upload queued", "bytes", len(body), "elapsed", time.Since(started))
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if err := r.store.ingestBody(request.Context(), body); err != nil {
		if errors.Is(err, errInvalidWorkout) {
			http.Error(w, "expected a Health Auto Export Workouts JSON document", http.StatusBadRequest)
			return
		}
		r.logger.Error("could not save workout upload", "error", err)
		http.Error(w, "could not save upload", http.StatusServiceUnavailable)
		return
	}
	r.logger.InfoContext(request.Context(), "workout upload processed", "bytes", len(body), "elapsed", time.Since(started))
	w.WriteHeader(http.StatusNoContent)
}

func (r receiver) activities(w http.ResponseWriter, request *http.Request) {
	started := time.Now()
	current, err := r.store.loadFeed(request.Context())
	if err != nil {
		r.logger.Error("could not load activities", "error", err)
		http.Error(w, "could not load activities", http.StatusServiceUnavailable)
		return
	}
	body, err := blogFeedJSON(current.body, r.activityIDKey)
	if err != nil {
		r.logger.Error("could not prepare activity feed")
		http.Error(w, "could not load activities", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(body); err != nil {
		r.logger.WarnContext(request.Context(), "could not send activity export", "error", err)
		return
	}
	r.logger.InfoContext(request.Context(), "activity feed served",
		"published", current.counts[feedIncluded], "distance_filtered", current.counts[feedShortDistance],
		"pace_filtered", current.counts[feedSlowPace], "duration_filtered", current.counts[feedShortDuration],
		"hidden", current.counts[feedHidden], "elapsed", time.Since(started))
}
