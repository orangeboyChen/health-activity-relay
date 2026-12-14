package relay

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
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
	if config.DataDir == "" || config.MaxBodyBytes <= 0 {
		return nil, errors.New("a data directory and a positive upload size limit are required")
	}
	if !validToken(config.IngestToken) || !validToken(config.ReadToken) || config.IngestToken == config.ReadToken {
		return nil, errors.New("distinct ingest and read tokens without whitespace are required")
	}
	store, err := openStore(config.DataDir)
	if err != nil {
		return nil, err
	}
	r := receiver{store: store, logger: logger, maxBodyBytes: config.MaxBodyBytes}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ingest", authorize(config.IngestToken, r.ingest))
	mux.HandleFunc("GET /activities.json", authorize(config.ReadToken, r.activities))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return mux, nil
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
	store        *store
	logger       *slog.Logger
	maxBodyBytes int64
}

func (r receiver) ingest(w http.ResponseWriter, request *http.Request) {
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
	items, err := parseWorkouts(body)
	if err != nil {
		http.Error(w, "expected a Health Auto Export Workouts JSON document", http.StatusBadRequest)
		return
	}
	if err := r.store.save(body, items); err != nil {
		r.logger.Error("could not save workout upload", "error", err)
		http.Error(w, "could not save upload", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (r receiver) activities(w http.ResponseWriter, _ *http.Request) {
	current := *r.store.snapshot.Load()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(current)
}
