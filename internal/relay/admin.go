package relay

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	_ "time/tzdata"
)

//go:embed admin/*.html admin/*.css admin/app.js admin/api.js
var adminFiles embed.FS

type adminService struct {
	store   postgresStore
	keys    *passkeys
	logger  *slog.Logger
	origin  string
	host    string
	limit   int64
	zone    *time.Location
	enqueue enqueueImport
	blog    *blogDeployment
	actions *relayActions
}

func newAdmin(store postgresStore, config ManagementConfig, logger *slog.Logger) (*adminService, error) {
	keys, err := newPasskeys(store.db, config)
	if err != nil {
		return nil, err
	}
	zone := time.UTC
	if config.ActivityZone != "" {
		zone, err = time.LoadLocation(config.ActivityZone)
		if err != nil || zone == time.Local {
			return nil, errors.New("ACTIVITY_TIME_ZONE must be a valid IANA time zone")
		}
	}
	u, _ := parseServiceURL(config.Origin)
	blog, err := newBlogDeployment(config.BlogRepository, config.BlogToken)
	if err != nil {
		return nil, err
	}
	a := &adminService{store: store, keys: keys, logger: logger, origin: strings.TrimSuffix(config.Origin, "/"), host: u.Host, limit: config.TCXLimit, zone: zone, blog: blog}
	if config.MCPAdminActionsEnabled {
		a.actions = &relayActions{admin: a, pending: make(map[string]*relayAction)}
	}
	return a, nil
}

func (a *adminService) mount(root *http.ServeMux) {
	sub := http.NewServeMux()
	files, _ := fs.Sub(adminFiles, "admin")
	page, _ := fs.ReadFile(files, "index.html")
	sub.Handle("GET /admin/{$}", http.StripPrefix("/admin/", http.FileServerFS(files)))
	sub.HandleFunc("GET /admin/activities/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(page))
	})
	for _, file := range []string{"app.js", "api.js", "style.css"} {
		sub.Handle("GET /admin/"+file, http.StripPrefix("/admin/", http.FileServerFS(files)))
	}
	sub.HandleFunc("GET /admin/api/status", a.status)
	if a.actions != nil {
		sub.HandleFunc("GET /admin/mcp-actions/{id}", a.actions.review)
		sub.HandleFunc("POST /admin/mcp-actions/{id}", a.actions.review)
	}
	if a.blog != nil {
		sub.HandleFunc("GET /admin/api/blog-deploy", a.blogDeploy)
		sub.HandleFunc("POST /admin/api/blog-deploy", a.blogDeploy)
	}
	sub.HandleFunc("POST /admin/api/register/begin", a.keys.begin(true))
	sub.HandleFunc("POST /admin/api/register/finish", a.keys.finish(true))
	sub.HandleFunc("POST /admin/api/login/begin", a.keys.begin(false))
	sub.HandleFunc("POST /admin/api/login/finish", a.keys.finish(false))
	sub.HandleFunc("POST /admin/api/logout", a.keys.end)
	sub.HandleFunc("GET /admin/api/activities", a.requireAdmin(a.activities))
	sub.HandleFunc("GET /admin/api/activities/{id}", a.requireAdmin(a.activityDetail(false)))
	sub.HandleFunc("GET /admin/api/activities/{id}/route", a.requireAdmin(a.activityDetail(true)))
	sub.HandleFunc("PUT /admin/api/activities/{id}/race", a.requireAdmin(a.updateRace))
	sub.HandleFunc("POST /admin/api/import/preview", a.requireAdmin(a.upload(false)))
	sub.HandleFunc("GET /admin/api/import/backfill", a.requireAdmin(a.archiveBackfillStatus))
	sub.HandleFunc("POST /admin/api/import/backfill", a.requireAdmin(a.enqueueArchiveBackfill))
	sub.HandleFunc("POST /admin/api/import", a.requireAdmin(a.upload(true)))
	sub.HandleFunc("POST /admin/api/import/{source}/preview", a.requireAdmin(a.upload(false)))
	sub.HandleFunc("POST /admin/api/import/{source}", a.requireAdmin(a.upload(true)))
	sub.HandleFunc("GET /admin/api/import/{id}", a.requireAdmin(a.importStatus))
	sub.HandleFunc("DELETE /admin/api/activities/{id}", a.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		a.deleteActivities(w, r, []string{r.PathValue("id")})
	}))
	sub.HandleFunc("POST /admin/api/activities/{id}/hide", a.requireAdmin(a.updateVisibility(true)))
	sub.HandleFunc("POST /admin/api/activities/{id}/show", a.requireAdmin(a.updateVisibility(false)))
	sub.HandleFunc("PATCH /admin/api/activities/{id}/kind", a.requireAdmin(a.updateKind))
	sub.HandleFunc("POST /admin/api/activities/bulk-delete", a.requireAdmin(a.bulkDelete))
	sub.HandleFunc("GET /admin/api/files/{id}", a.requireAdmin(a.file))
	root.Handle("/admin/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https://tile.openstreetmap.org; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if a.keys.openSetup && !strings.EqualFold(r.Host, a.host) {
			http.Error(w, "unexpected request host", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != a.origin {
			http.Error(w, "unexpected request origin", 403)
			return
		}
		sub.ServeHTTP(w, r)
	}))
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
func (a *adminService) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.keys.signedIn(r) {
			var enrolled bool
			if a.keys.openSetup {
				var err error
				enrolled, err = passkeyEnrolled(a.keys.db.WithContext(r.Context()))
				if err != nil {
					a.failed(w, err)
					return
				}
			}
			if !a.keys.openSetup || enrolled {
				http.Error(w, "sign in with your passkey", 401)
				return
			}
		}
		next(w, r)
	}
}
func (a *adminService) status(w http.ResponseWriter, r *http.Request) {
	user, err := a.keys.user(r.Context())
	if err != nil {
		a.failed(w, err)
		return
	}
	enrolled := len(user.keys) > 0
	signedIn := a.keys.signedIn(r)
	writeJSON(w, map[string]bool{
		"signedIn": signedIn || (a.keys.openSetup && !enrolled),
		"enrolled": enrolled, "canBootstrap": a.keys.bootstrap != "",
		"blogDeployment":  signedIn && a.blog != nil,
		"archiveBackfill": a.enqueue != nil,
	})
}
func (a *adminService) failed(w http.ResponseWriter, err error) {
	if errors.Is(err, errNotFound) {
		http.Error(w, "activity or file not found", 404)
		return
	}
	if errors.Is(err, errMergeConflict) {
		http.Error(w, "the selected activity changed; preview the import again", 409)
		return
	}
	if errors.Is(err, errDeletedActivity) || errors.Is(err, errActivityWithoutTCX) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	a.logger.Error("management operation failed", "error", err)
	http.Error(w, "management service is temporarily unavailable", 503)
}
func (a *adminService) activities(w http.ResponseWriter, r *http.Request) {
	filter, err := parseActivityList(r.URL.Query(), a.zone)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := a.store.list(r.Context(), filter)
	if err != nil {
		a.failed(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(items)
}

func (a *adminService) activityDetail(requireRoute bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var row relayActivityRow
		err := a.store.db.WithContext(r.Context()).Select("data", "kind_override", "race_name", "race_url", "deleted").
			Take(&row, clause.Eq{Column: "id", Value: r.PathValue("id")}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			a.failed(w, errNotFound)
			return
		}
		if err != nil {
			a.failed(w, err)
			return
		}
		item, err := activityJSON(row)
		if err != nil {
			a.failed(w, err)
			return
		}
		if !hasActivityRoute(item["route"]) {
			if requireRoute {
				http.Error(w, "No GPS route was recorded for this activity.", http.StatusNotFound)
				return
			}
			delete(item, "route")
		}
		writeJSON(w, struct {
			Activity map[string]json.RawMessage `json:"activity"`
			Zone     string                     `json:"timeZone"`
			Deleted  bool                       `json:"deleted,omitempty"`
		}{item, a.zone.String(), row.Deleted})
	}
}
func (a *adminService) updateVisibility(hidden bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		if err := a.store.setActivityHidden(r.Context(), r.PathValue("id"), hidden); err != nil {
			a.failed(w, err)
			return
		}
		a.logger.InfoContext(r.Context(), "activity visibility updated", "hidden", hidden, "elapsed", time.Since(started))
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *adminService) updateKind(w http.ResponseWriter, r *http.Request) {
	var change struct {
		Kind string `json:"kind"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil || json.Unmarshal(body, &change) != nil || !isFootTrackKind(change.Kind) {
		http.Error(w, "choose outdoor running, outdoor walking, or hiking", http.StatusBadRequest)
		return
	}
	started := time.Now()
	if err := a.store.setActivityKind(r.Context(), r.PathValue("id"), change.Kind); err != nil {
		a.failed(w, err)
		return
	}
	a.logger.InfoContext(r.Context(), "activity type saved", "kind", change.Kind, "elapsed", time.Since(started))
	w.WriteHeader(http.StatusNoContent)
}

func (a *adminService) bulkDelete(w http.ResponseWriter, r *http.Request) {
	var batch struct {
		IDs []string `json:"ids"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128*1024))
	if err != nil || json.Unmarshal(body, &batch) != nil ||
		len(batch.IDs) == 0 || len(batch.IDs) > 100 || slices.Contains(batch.IDs, "") {
		http.Error(w, "provide 1 to 100 activity IDs", http.StatusBadRequest)
		return
	}
	slices.Sort(batch.IDs)
	a.deleteActivities(w, r, slices.Compact(batch.IDs))
}

func (a *adminService) deleteActivities(w http.ResponseWriter, r *http.Request, ids []string) {
	started := time.Now()
	if err := a.store.deleteActivities(r.Context(), ids); err != nil {
		a.failed(w, err)
		return
	}
	a.logger.InfoContext(r.Context(), "activities permanently deleted", "count", len(ids), "elapsed", time.Since(started))
	w.WriteHeader(http.StatusNoContent)
}

func (a *adminService) file(w http.ResponseWriter, r *http.Request) {
	file, data, err := a.store.download(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failed(w, err)
		return
	}
	defer data.Close()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, data)
}

type fileProblem struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

var errInvalidTCXImport = errors.New("the upload does not contain a valid TCX activity")

func parseImportedTCX(files []original, source string) ([]importFile, []fileProblem) {
	ready := []importFile{}
	problems := []fileProblem{}
	for _, file := range files {
		imported, err := parseTCX(file, source)
		if err != nil {
			problems = append(problems, fileProblem{file.Name, err.Error()})
			continue
		}
		ready = append(ready, imported)
	}
	return ready, problems
}

func (a *adminService) archiveBackfillStatus(w http.ResponseWriter, r *http.Request) {
	var status relayImportJob
	err := a.store.db.WithContext(r.Context()).Select("id", "state", "message").
		Where("source = ?", archiveTCXBackfill).Order("created_at DESC, id DESC").Take(&status).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		writeJSON(w, nil)
		return
	}
	if err != nil {
		a.failed(w, err)
		return
	}
	writeJSON(w, status)
}

func (a *adminService) enqueueArchiveBackfill(w http.ResponseWriter, r *http.Request) {
	if a.enqueue == nil {
		http.Error(w, "the background import worker is unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := a.enqueue(r.Context(), importRequest{Source: archiveTCXBackfill, Limit: a.limit}, nil)
	if err != nil {
		a.failed(w, err)
		return
	}
	writeQueuedImport(w, id)
}

func (a *adminService) importStatus(w http.ResponseWriter, r *http.Request) {
	var status relayImportJob
	err := a.store.db.WithContext(r.Context()).Select("id", "state", "message").Take(&status, clause.Eq{Column: "id", Value: r.PathValue("id")}).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		http.Error(w, "import not found", http.StatusNotFound)
		return
	}
	if err != nil {
		a.failed(w, err)
		return
	}
	writeJSON(w, status)
}

func (a *adminService) enqueueTCX(w http.ResponseWriter, r *http.Request, source string) {
	contentType := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		http.Error(w, "choose TCX or ZIP files to upload", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.limit))
	var max *http.MaxBytesError
	switch {
	case errors.As(err, &max):
		http.Error(w, "upload exceeds the import size or file limit", http.StatusRequestEntityTooLarge)
	case err != nil:
		http.Error(w, "could not read upload", http.StatusBadRequest)
	default:
		id, err := a.enqueue(r.Context(), importRequest{Source: source, ContentType: contentType, Limit: a.limit}, body)
		if err != nil {
			a.failed(w, err)
			return
		}
		writeQueuedImport(w, id)
	}
}

func writeQueuedImport(w http.ResponseWriter, id string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "/admin/api/import/"+id)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]string{"id": id})
}

func (a *adminService) upload(commit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		source := r.PathValue("source")
		switch source {
		case "":
			source = "tcx"
		case "xiaomi", "zepp":
		default:
			http.Error(w, "invalid import source", http.StatusBadRequest)
			return
		}
		if commit && a.enqueue != nil {
			a.enqueueTCX(w, r, source)
			return
		}
		started := time.Now()
		files, merges, err := readImport(w, r, a.limit)
		if err != nil {
			var max *http.MaxBytesError
			if errors.Is(err, errImportLimit) || errors.As(err, &max) {
				http.Error(w, "upload exceeds the import size or file limit", 413)
			} else {
				http.Error(w, err.Error(), 400)
			}
			return
		}
		ready, problems := parseImportedTCX(files, source)
		if commit {
			if len(ready) == 0 {
				http.Error(w, errInvalidTCXImport.Error(), 400)
				return
			}
			if err := a.store.importFiles(r.Context(), source, ready, merges); err != nil {
				a.failed(w, err)
				return
			}
			activities := 0
			for _, file := range ready {
				activities += len(file.Workouts)
			}
			a.logger.InfoContext(r.Context(), "TCX import processed", "files", len(ready),
				"rejected_files", len(problems), "activities", activities, "elapsed", time.Since(started))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		items, err := a.store.preview(r.Context(), ready)
		if err != nil {
			a.failed(w, err)
			return
		}
		writeJSON(w, map[string]any{"activities": items, "problems": problems})
	}
}

func readImport(w http.ResponseWriter, r *http.Request, limit int64) ([]original, map[string]string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	multipart, err := r.MultipartReader()
	if err != nil {
		return nil, nil, errors.New("choose TCX or ZIP files to upload")
	}
	originals := []original{}
	merges := map[string]string{}
	remaining := limit
	for {
		part, err := multipart.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		switch part.FormName() {
		case "files":
			data, err := io.ReadAll(part)
			if err != nil {
				return nil, nil, err
			}
			if err := collectTCX(part.FileName(), data, &remaining, &originals); err != nil {
				return nil, nil, err
			}
		case "merges":
			data, err := io.ReadAll(io.LimitReader(part, 64*1024+1))
			if err != nil || len(data) > 64*1024 || json.Unmarshal(data, &merges) != nil {
				return nil, nil, errors.New("invalid merge selection")
			}
		}
		_ = part.Close()
	}
	if len(originals) == 0 {
		return nil, nil, errors.New("the upload does not contain any TCX files")
	}
	return originals, merges, nil
}
