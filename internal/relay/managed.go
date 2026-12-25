package relay

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/orangeboyChen/health-activity-relay/internal/mcpoauth"
	"github.com/orangeboyChen/health-activity-relay/internal/mcpsidecar"
	"github.com/orangeboyChen/health-activity-relay/internal/trainingmcp"
)

type ManagementConfig struct {
	DatabaseURL               string
	Endpoint                  string
	Bucket                    string
	Region                    string
	AccessKey                 string
	SecretKey                 string
	Origin                    string
	RPID                      string
	RPDisplayName             string
	ActivityZone              string
	MCP                       mcpoauth.Config
	MCPSidecar                mcpsidecar.Config
	MCPSidecarStatus          mcpsidecar.Status
	MCPPublicOrigin           string
	WorkoutEventsHost         string
	WorkoutEventsEnabled      bool
	WorkoutEventsAllowedCIDRs []netip.Prefix
	BootstrapToken            string
	BlogRepository            string
	BlogToken                 string
	TCXLimit                  int64
	ImportLegacy              bool
	OpenSetup                 bool
}

// ManagementFromEnv supports the standalone filesystem relay when DATABASE_URL is absent.
func ManagementFromEnv(env func(string) string) (ManagementConfig, error) {
	c := ManagementConfig{
		DatabaseURL: env("DATABASE_URL"), Endpoint: env("S3_ENDPOINT"),
		MCPPublicOrigin:      env("MCP_PUBLIC_ORIGIN"),
		WorkoutEventsHost:    env("MCP_EVENTS_CALLBACK_HOST"),
		WorkoutEventsEnabled: env("MCP_EVENTS_ENABLED") == "true",
		MCP:                  mcpoauth.FromEnv(env),
		Bucket:               env("S3_BUCKET"), Region: env("S3_REGION"), AccessKey: env("S3_ACCESS_KEY"),
		SecretKey: env("S3_SECRET_KEY"), Origin: env("ADMIN_ORIGIN"),
		RPID: env("WEBAUTHN_RP_ID"), RPDisplayName: env("WEBAUTHN_RP_DISPLAY_NAME"), ActivityZone: env("ACTIVITY_TIME_ZONE"),
		BootstrapToken: env("ADMIN_BOOTSTRAP_TOKEN"), TCXLimit: 64 * 1024 * 1024,
		BlogRepository: env("BLOG_GITHUB_REPOSITORY"), BlogToken: env("BLOG_GITHUB_TOKEN"),
	}
	var err error
	c.MCPSidecar, err = mcpsidecar.FromEnv(env)
	if err != nil {
		return c, err
	}
	if c.MCPSidecar.Enabled() && (c.WorkoutEventsEnabled || c.WorkoutEventsHost != "") {
		c.MCPSidecarStatus, err = c.MCPSidecar.Status(env)
		if err != nil {
			return c, err
		}
	}
	c.WorkoutEventsAllowedCIDRs, err = parseWorkoutCallbackCIDRs(env("MCP_EVENTS_ALLOWED_CIDRS"))
	if err != nil {
		return c, err
	}
	if c.DatabaseURL == "" {
		if c.MCP.Enabled() || c.MCPSidecar.Enabled() || c.WorkoutEventsHost != "" || c.WorkoutEventsEnabled {
			return c, errors.New("MCP OAuth requires managed storage (DATABASE_URL)")
		}
		if c.MCP.BearerToken != "" {
			return c, errors.New("MCP_BEARER_TOKEN requires managed storage (DATABASE_URL)")
		}
		return c, nil
	}
	if raw := env("MAX_TCX_BYTES"); raw != "" {
		limit, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || limit <= 0 || limit == int64(^uint64(0)>>1) {
			return c, errors.New("MAX_TCX_BYTES must be a positive integer below the maximum int64 value")
		}
		c.TCXLimit = limit
	}
	for key, value := range map[string]*bool{
		"ADMIN_OPEN_SETUP": &c.OpenSetup, "IMPORT_LEGACY_UPLOADS": &c.ImportLegacy,
	} {
		if raw := env(key); raw != "" {
			enabled, err := strconv.ParseBool(raw)
			if err != nil {
				return c, errors.New(key + " must be true or false")
			}
			*value = enabled
		}
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	return c, nil
}

func NewManaged(ctx context.Context, config Config, c ManagementConfig, logger *slog.Logger) (http.Handler, func(), error) {
	return newManaged(ctx, config, c, logger, true)
}

func newManaged(ctx context.Context, config Config, c ManagementConfig, logger *slog.Logger, worker bool) (http.Handler, func(), error) {
	if err := validateConfig(config); err != nil {
		return nil, nil, err
	}
	if c.BootstrapToken != "" && (c.BootstrapToken == config.IngestToken || c.BootstrapToken == config.ReadToken) {
		return nil, nil, errors.New("the administrator setup token must be different from the relay API tokens")
	}
	// Trust only configured origins, never a request Host or forwarding header.
	mcpOrigin := cmp.Or(c.MCPPublicOrigin, c.Origin)
	if c.MCPSidecar.Enabled() && c.MCP.Enabled() {
		return nil, nil, errors.New("remove native OAUTH_* settings in sidecar mode")
	}
	if err := c.MCPSidecar.CheckKey(c.MCP.BearerToken); err != nil {
		return nil, nil, err
	}
	if err := c.MCP.Validate(mcpOrigin); err != nil {
		return nil, nil, err
	}
	eventsEnabled := c.WorkoutEventsEnabled || c.WorkoutEventsHost != ""
	if eventsEnabled && !c.MCP.Enabled() && !c.MCPSidecar.Enabled() {
		return nil, nil, errors.New("MCP workout events require OAuth")
	}
	if c.WorkoutEventsHost != "" && !validWorkoutCallbackHost(c.WorkoutEventsHost) {
		return nil, nil, errors.New("MCP_EVENTS_CALLBACK_HOST must be an exact HTTPS callback hostname")
	}
	objects, err := newS3Archive(c)
	if err != nil {
		return nil, nil, err
	}
	logger.Info("opening activity database")
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	db, closeDB, err := openPostgresWithNativeOAuth(startup, c.DatabaseURL, !c.MCPSidecar.Enabled())
	if err != nil {
		return nil, nil, err
	}
	s := postgresStore{db: db, archive: objects}
	admin, err := newAdmin(s, c, logger)
	if err == nil {
		err = s.purgeDeletedActivities(startup)
	}
	if err == nil && c.ImportLegacy {
		err = s.importLegacy(ctx, config.DataDir)
	}
	if err != nil {
		closeDB()
		return nil, nil, err
	}
	var enqueue enqueueImport
	if eventsEnabled {
		s.events = &workoutEvents{db: db, binding: c.MCP.EventBinding(mcpOrigin), host: c.WorkoutEventsHost, client: workoutWebhookClient(c.WorkoutEventsAllowedCIDRs), logger: logger}
		if c.MCPSidecar.Enabled() {
			if c.MCPSidecarStatus.Owner() == "" {
				closeDB()
				return nil, nil, errors.New("MCP sidecar grant status is required for workout events")
			}
			s.events.binding = c.MCPSidecarStatus.Owner()
			s.events.grantCheck = c.MCPSidecarStatus.Active
		}
	}
	if worker {
		queue := managedImports{store: s, objects: objects, logger: logger, wake: make(chan struct{}, 1)}
		workerCtx, stop := context.WithCancel(ctx)
		var workers sync.WaitGroup
		if s.events != nil {
			workers.Go(func() { s.events.run(workerCtx) })
		}
		if admin.blog != nil {
			queue.store.blogFeedKey = []byte(config.IngestToken)
			workers.Go(func() { runBlogDeployWorker(workerCtx, s.db, admin.blog, logger) })
		}
		workers.Go(func() {
			runImportWorker(workerCtx, queue.wake, func(ctx context.Context) bool {
				imported := queue.runOne(ctx)
				removed, err := s.removeUnusedOriginal(ctx)
				if err != nil && ctx.Err() == nil {
					logger.Warn("original archive cleanup will retry", "error", err)
				}
				return imported || removed
			})
		})
		enqueue = queue.enqueue
		admin.enqueue = enqueue
		closeStorage := closeDB
		closeDB = func() {
			stop()
			workers.Wait()
			closeStorage()
		}
	}
	mux := relayMux(config, logger, s, enqueue)
	admin.mount(mux)
	trainingHandler := trainingmcp.NewHandler(trainingMCPStore{s, config.MaxBodyBytes, c.TCXLimit}, logger)
	if s.events != nil {
		trainingHandler = s.events.wrap(trainingHandler)
	}
	if c.MCPSidecar.Enabled() {
		mux.Handle("/mcp", c.MCPSidecar.Protect(c.MCP.BearerToken, trainingHandler))
	} else {
		c.MCP.Mount(mux, mcpOrigin, db, trainingHandler)
	}
	return mux, closeDB, nil
}

func (s postgresStore) importLegacy(ctx context.Context, dataDir string) error {
	dir := filepath.Join(dataDir, "uploads")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return err
		}
		if err = s.ingestBody(ctx, body); err != nil {
			return err
		}
	}
	return nil
}

type s3Archive struct {
	client *minio.Client
	bucket string
}

func parseServiceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("expected an HTTP or HTTPS origin")
	}
	return u, nil
}
func newS3Archive(c ManagementConfig) (s3Archive, error) {
	u, err := parseServiceURL(c.Endpoint)
	if err != nil || c.Bucket == "" || c.AccessKey == "" || c.SecretKey == "" {
		return s3Archive{}, errors.New("set S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY and S3_SECRET_KEY")
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds: credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""), Secure: u.Scheme == "https", Region: c.Region,
		BucketLookup: minio.BucketLookupPath,
	})
	return s3Archive{client: client, bucket: c.Bucket}, err
}
func (a s3Archive) put(ctx context.Context, key string, data []byte) error {
	_, err := a.client.PutObject(ctx, a.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "application/gzip"})
	return err
}
func (a s3Archive) get(ctx context.Context, key string) (io.ReadCloser, error) {
	return a.client.GetObject(ctx, a.bucket, key, minio.GetObjectOptions{})
}

func (a s3Archive) exists(ctx context.Context, key string) (bool, error) {
	_, err := a.client.StatObject(ctx, a.bucket, key, minio.StatObjectOptions{})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return false, nil
	}
	return err == nil, err
}

func (a s3Archive) remove(ctx context.Context, key string) error {
	err := a.client.RemoveObject(ctx, a.bucket, key, minio.RemoveObjectOptions{})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil
	}
	return err
}
