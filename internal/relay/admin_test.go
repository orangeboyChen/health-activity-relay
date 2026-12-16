package relay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/fxamacker/cbor/v2"
	"github.com/minio/minio-go/v7"
)

const adminOrigin = "https://activity.example.internal"
const setupToken = "integration-example-bootstrap-credential"

func databaseForTest(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set TEST_DATABASE_URL for managed integration tests")
	}
	target, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid test database URL")
	}
	maintenance := *target
	password, _ := target.User.Password()
	maintenance.User = url.User(target.User.Username())
	name := "relay_test_" + strings.ToLower(rand.Text())
	command := func(ctx context.Context, tool string, args ...string) ([]byte, error) {
		args = append([]string{"--no-password", "--maintenance-db", maintenance.String()}, args...)
		cmd := exec.CommandContext(ctx, tool, args...)
		cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
		return cmd.CombinedOutput()
	}
	if out, err := command(t.Context(), "createdb", name); err != nil {
		t.Fatalf("create test database: %v: %s", err, out)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if out, err := command(ctx, "dropdb", "--if-exists", "--force", name); err != nil {
			t.Errorf("drop test database: %v: %s", err, out)
		}
	})
	target.Path, target.RawPath = "/"+name, ""
	return target.String()
}
func managedForTest(t *testing.T) (Config, ManagementConfig, http.Handler) {
	t.Helper()
	c := ManagementConfig{
		DatabaseURL: databaseForTest(t), Origin: adminOrigin, BootstrapToken: setupToken, TCXLimit: 8192,
		Endpoint: os.Getenv("TEST_S3_ENDPOINT"), Bucket: "relay-" + strings.ToLower(rand.Text()), Region: "us-east-1",
		AccessKey: "relay-test", SecretKey: "relay-test-secret", ImportLegacy: true,
	}
	if access := os.Getenv("TEST_S3_ACCESS_KEY"); access != "" {
		c.AccessKey, c.SecretKey = access, os.Getenv("TEST_S3_SECRET_KEY")
	}
	if c.Endpoint == "" {
		t.Fatal("set TEST_S3_ENDPOINT with TEST_DATABASE_URL")
	}
	objects, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = objects.client.MakeBucket(t.Context(), c.Bucket, minio.MakeBucketOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for object := range objects.client.ListObjects(ctx, c.Bucket, minio.ListObjectsOptions{Recursive: true}) {
			if object.Err == nil {
				_ = objects.client.RemoveObject(ctx, c.Bucket, object.Key, minio.RemoveObjectOptions{})
			}
		}
		_ = objects.client.RemoveBucket(ctx, c.Bucket)
	})
	config := testConfig(t)
	if err := os.Mkdir(filepath.Join(config.DataDir, "uploads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.DataDir, "uploads", "example.json"), readFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	h, closeDB, err := newManagedTest(t.Context(), config, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	return config, c, h
}

type simulatedKey struct {
	id      []byte
	signing *ecdsa.PrivateKey
}

func makeKey(t *testing.T) simulatedKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return simulatedKey{[]byte(rand.Text()), key}
}
func keyReply(t *testing.T, option []byte, key simulatedKey, registration bool) []byte {
	t.Helper()
	var options struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(option, &options); err != nil || options.PublicKey.Challenge == "" {
		t.Fatalf("bad challenge: %s (%v)", option, err)
	}
	operation := "webauthn.get"
	flags := byte(0x05)
	if registration {
		operation = "webauthn.create"
		flags = 0x45
	}
	host := sha256.Sum256([]byte("activity.example.internal"))
	auth := append(append([]byte{}, host[:]...), flags, 0, 0, 0, 0)
	client, _ := json.Marshal(map[string]any{"type": operation, "challenge": options.PublicKey.Challenge, "origin": adminOrigin})
	urlEncode := base64.RawURLEncoding.EncodeToString
	reply := map[string]any{"clientDataJSON": urlEncode(client)}
	if registration {
		encoded, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: key.signing.X.FillBytes(make([]byte, 32)), -3: key.signing.Y.FillBytes(make([]byte, 32))})
		if err != nil {
			t.Fatal(err)
		}
		auth = append(auth, make([]byte, 16)...)
		auth = binary.BigEndian.AppendUint16(auth, uint16(len(key.id)))
		auth = append(auth, key.id...)
		auth = append(auth, encoded...)
		object, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
		if err != nil {
			t.Fatal(err)
		}
		reply["attestationObject"] = urlEncode(object)
	} else {
		clientHash := sha256.Sum256(client)
		signed := sha256.Sum256(append(auth, clientHash[:]...))
		signature, err := ecdsa.SignASN1(rand.Reader, key.signing, signed[:])
		if err != nil {
			t.Fatal(err)
		}
		reply["signature"] = urlEncode(signature)
		reply["authenticatorData"] = urlEncode(auth)
	}
	body, _ := json.Marshal(map[string]any{"id": urlEncode(key.id), "rawId": urlEncode(key.id), "type": "public-key", "response": reply, "clientExtensionResults": map[string]any{}})
	return body
}

func TestManagedActivityLifecycle(t *testing.T) {
	config, c, h := managedForTest(t)
	do := func(method, path, typ string, body io.Reader, token, origin string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, body)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if typ != "" {
			r.Header.Set("Content-Type", typ)
		}
		if token != "" {
			r.Header.Set("X-Bootstrap-Token", token)
		}
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	check := func(resp *httptest.ResponseRecorder, want int, contains string) {
		t.Helper()
		if resp.Code != want || !strings.Contains(resp.Body.String(), contains) {
			t.Fatalf("got %d, want %d and %q: %s", resp.Code, want, contains, resp.Body)
		}
	}
	check(do("GET", "/admin/", "", nil, "", ""), 200, "Activity log")
	check(do("GET", "/admin/", "", nil, "", ""), 200, `type="module" src="/admin/app.js"`)
	check(do("GET", "/admin/app.js", "", nil, "", ""), 200, "async function")
	apiModule := do("GET", "/admin/api.js", "", nil, "", "")
	check(apiModule, 200, "export async function readJSON")
	if !strings.Contains(apiModule.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("incorrect MIME type for the compiled module: %s", apiModule.Header().Get("Content-Type"))
	}
	check(do("GET", "/admin/api/status", "", nil, "", ""), 200, `"enrolled":false`)
	check(do("GET", "/admin/api/activities", "", nil, "", ""), 401, "sign in")
	check(do("GET", "/admin/api/import/backfill", "", nil, "", ""), 401, "sign in")
	check(do("POST", "/admin/api/import/backfill", "", nil, "", adminOrigin), 401, "sign in")
	check(do("GET", "/admin/activities/smoke-run-001", "", nil, "", ""), 200, `id="route-detail"`)
	check(do("GET", "/admin/api/activities/smoke-run-001/route", "", nil, "", ""), 401, "sign in")
	check(do("GET", "/admin/api/activities/smoke-run-001", "", nil, "", ""), 401, "sign in")
	check(do("PUT", "/admin/api/activities/smoke-run-001/race", "", nil, "", ""), 403, "unexpected request origin")
	check(do("PUT", "/admin/api/activities/smoke-run-001/race", "", nil, "", adminOrigin), 401, "sign in")
	check(do("POST", "/admin/api/register/begin", "", nil, setupToken, "https://elsewhere.test"), 403, "unexpected request origin")
	check(do("POST", "/admin/api/register/begin", "", nil, "incorrect", adminOrigin), 401, "administrator")
	check(do("POST", "/admin/api/login/begin", "", nil, "", adminOrigin), 400, "could not start")
	check(do("POST", "/admin/api/login/finish", "", nil, "", adminOrigin), 400, "start passkey")
	key := makeKey(t)
	signIn := func(operation, token string, session *http.Cookie, key simulatedKey) *http.Cookie {
		t.Helper()
		var cookies []*http.Cookie
		if session != nil {
			cookies = append(cookies, session)
		}
		begin := do("POST", "/admin/api/"+operation+"/begin", "", nil, token, adminOrigin, cookies...)
		check(begin, 200, "challenge")
		cookies = append(cookies, begin.Result().Cookies()[0])
		reply := keyReply(t, begin.Body.Bytes(), key, operation == "register")
		finish := do("POST", "/admin/api/"+operation+"/finish", "application/json", bytes.NewReader(reply), "", adminOrigin, cookies...)
		check(finish, 204, "")
		for _, cookie := range finish.Result().Cookies() {
			if cookie.Name == sessionCookie {
				return cookie
			}
		}
		t.Fatal("missing administrator session")
		return nil
	}
	session := signIn("register", setupToken, nil, key)
	check(do("POST", "/admin/api/register/begin", "", nil, setupToken, adminOrigin), 401, "administrator")
	check(do("GET", "/admin/api/status", "", nil, "", "", session), 200, `"signedIn":true`)
	var listing struct {
		Items []struct {
			ID      string `json:"id"`
			Sources []struct {
				File string `json:"file"`
			} `json:"sources"`
		} `json:"items"`
	}
	before := do("GET", "/admin/api/activities", "", nil, "", "", session)
	check(before, 200, "smoke-run-001")
	check(before, 200, `"hasRoute":true`)
	route := do("GET", "/admin/api/activities/smoke-run-001/route", "", nil, "", "", session)
	check(route, 200, `"route":[[`)
	if route.Header().Get("Cache-Control") != "no-store" || !strings.Contains(route.Header().Get("Content-Security-Policy"), " https://tile.openstreetmap.org") {
		t.Fatal("route should be private and allow the OpenStreetMap basemap")
	}
	check(do("GET", "/admin/api/activities/missing/route", "", nil, "", "", session), 404, "not found")
	if err := json.Unmarshal(before.Body.Bytes(), &listing); err != nil || len(listing.Items) != 1 || len(listing.Items[0].Sources) != 1 {
		t.Fatalf("legacy import: %s", before.Body)
	}
	jsonID := listing.Items[0].Sources[0].File
	check(do("GET", "/admin/api/files/"+jsonID, "", nil, "", "", session), 200, `"workouts"`)
	check(do("GET", "/admin/api/files/invalid", "", nil, "", "", session), 404, "not found")
	check(do("DELETE", "/admin/api/activities/invalid", "", nil, "", adminOrigin, session), 404, "not found")

	z := tcxZIP(t, "workouts/export.tcx", []byte(sampleTCX))
	post := func(operation, name string, data []byte, merges string) *httptest.ResponseRecorder {
		ct, body := uploadForm(t, operation, name, data, merges)
		return do("POST", "/admin/api/"+operation, ct, body, "", adminOrigin, session)
	}
	preview := post("import/preview", "joyrun.zip", z, "")
	check(preview, 200, "smoke-run-001")
	var decoded struct {
		Activities []previewItem `json:"activities"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &decoded); err != nil || len(decoded.Activities) != 1 || len(decoded.Activities[0].Matches) != 1 {
		t.Fatalf("%s", preview.Body)
	}
	merges, _ := json.Marshal(map[string]string{decoded.Activities[0].Key: "smoke-run-001"})
	stale, _ := json.Marshal(map[string]string{decoded.Activities[0].Key: "not-a-match"})
	check(post("import", "joyrun.zip", z, string(stale)), 409, "preview")
	check(post("import", "joyrun.zip", z, string(merges)), 204, "")
	check(post("import/preview", "joyrun.zip", z, ""), 200, `"duplicate":true`)
	check(post("import", "joyrun.zip", z, string(merges)), 204, "")
	check(post("import/preview", "broken.tcx", []byte("broken"), ""), 200, "invalid TCX file")
	check(post("import", "broken.tcx", []byte("broken"), ""), 400, "valid TCX")
	check(post("import/preview", "oversized.zip", bytes.Repeat([]byte{'x'}, 9000), ""), 413, "size")
	short := strings.Replace(strings.Replace(sampleTCX, "4990", "1200", 1), "23:01:00", "22:01:00", 1)
	check(post("import", "short.tcx", []byte(short), ""), 204, "")
	withSources := do("GET", "/admin/api/activities", "", nil, "", "", session)
	check(withSources, 200, "1.2")
	if err := json.Unmarshal(withSources.Body.Bytes(), &listing); err != nil || len(listing.Items) != 2 || len(listing.Items[0].Sources) != 2 {
		t.Fatalf("expected one merged activity and a short run: %s", withSources.Body)
	}
	tcxID := listing.Items[0].Sources[1].File
	check(do("GET", "/admin/api/activities?source=health", "", nil, "", "", session), 200, `"total":1`)
	tcxs := do("GET", "/admin/api/activities?source=tcx&kind=run&year=2026&limit=1", "", nil, "", "", session)
	check(tcxs, 200, `"total":2`)
	check(tcxs, 200, "smoke-run-001")
	check(do("GET", "/admin/api/activities?source=invalid", "", nil, "", "", session), 400, "invalid activity source")
	check(do("GET", "/admin/api/files/"+tcxID, "", nil, "", "", session), 200, "TrainingCenterDatabase")
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")

	check(do("DELETE", "/admin/api/activities/smoke-run-001", "", nil, "", adminOrigin, session), 204, "")
	check(do("GET", "/admin/api/activities?source=tcx&status=all", "", nil, "", "", session), 200, `"total":1`)
	check(do("GET", "/admin/api/files/"+jsonID, "", nil, "", "", session), 404, "not found")
	check(do("GET", "/admin/api/files/"+tcxID, "", nil, "", "", session), 404, "not found")
	check(post("import/preview", "joyrun.zip", z, ""), 200, `"duplicate":false`)
	check(request(h, "POST", "/ingest", config.IngestToken, "application/json", bytes.NewReader(readFixture(t))), 204, "")
	assertFeedIDs(t, h, config.ReadToken, "smoke-run-001")
	check(request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(`{"other":[]}`)), 400, "Workouts")
	check(request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(`{"workouts":[]}`)), 204, "")

	session = signIn("register", "", session, makeKey(t))
	check(do("POST", "/admin/api/logout", "", nil, "", adminOrigin, session), 204, "")
	check(do("GET", "/admin/api/activities", "", nil, "", "", session), 401, "sign in")
	begun := do("POST", "/admin/api/login/begin", "", nil, "", adminOrigin)
	check(begun, 200, "challenge")
	check(do("POST", "/admin/api/login/finish", "application/json", strings.NewReader("{}"), "", adminOrigin, begun.Result().Cookies()[0]), 401, "verification failed")
	session = signIn("login", "", nil, key)
	check(do("GET", "/admin/api/activities", "", nil, "", "", session), 200, "smoke-run-001")
	c.ImportLegacy = false
	restarted, closeDB, err := newManagedTest(t.Context(), config, c, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if !bytes.Contains(export(t, restarted), []byte(blogActivityID([]byte("writer"), "smoke-run-001"))) {
		t.Fatal("managed feed did not survive restart")
	}
}

func TestManagementConfiguration(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://example", "MAX_TCX_BYTES": "5", "IMPORT_LEGACY_UPLOADS": "true"}
	value := func(key string) string { return env[key] }
	c, err := ManagementFromEnv(value)
	if err != nil || c.TCXLimit != 5 || c.Region != "us-east-1" || !c.ImportLegacy {
		t.Fatalf("%+v %v", c, err)
	}
	env["MAX_TCX_BYTES"] = "invalid"
	if _, err = ManagementFromEnv(value); err == nil {
		t.Fatal("invalid size accepted")
	}
	delete(env, "MAX_TCX_BYTES")
	env["IMPORT_LEGACY_UPLOADS"] = "invalid"
	if _, err = ManagementFromEnv(value); err == nil {
		t.Fatal("invalid flag accepted")
	}
	for _, origin := range []string{"http://example.com", "https://example.com/a", "https://example.com?x=1"} {
		if _, err := newPasskeys(nil, ManagementConfig{Origin: origin}); err == nil {
			t.Fatalf("invalid origin %s accepted", origin)
		}
	}
	if _, err := newPasskeys(nil, ManagementConfig{Origin: adminOrigin, BootstrapToken: "bad"}); err == nil {
		t.Fatal("weak bootstrap accepted")
	}
	if _, err := newS3Archive(ManagementConfig{}); err == nil {
		t.Fatal("missing S3 configuration accepted")
	}
	if _, _, err := newManagedTest(t.Context(), testConfig(t), ManagementConfig{}, slog.Default()); err == nil {
		t.Fatal("missing database backend accepted")
	}
}

type unavailableArchive struct{ corrupted bool }

func (a unavailableArchive) exists(context.Context, string) (bool, error) {
	return false, errors.New("archive unavailable")
}

func (a unavailableArchive) remove(context.Context, string) error {
	return errors.New("archive unavailable")
}

func (a unavailableArchive) put(context.Context, string, []byte) error {
	return errors.New("archive unavailable")
}
func (a unavailableArchive) get(context.Context, string) (io.ReadCloser, error) {
	if a.corrupted {
		return io.NopCloser(strings.NewReader("unreadable gzip object")), nil
	}
	return nil, errors.New("archive unavailable")
}

func TestManagedArchiveFailureAndClosedDatabase(t *testing.T) {
	ctx := t.Context()
	db, closeDB, err := openPostgres(ctx, databaseForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	s := postgresStore{db: db, archive: unavailableArchive{}}
	if err := s.ingestBody(ctx, readFixture(t)); err == nil {
		t.Fatal("unarchived upload was acknowledged")
	}
	data, err := s.loadFeed(ctx)
	if err != nil || bytes.Contains(data.body, []byte("smoke-run-001")) {
		t.Fatalf("unarchived activity was published: %s, %v", data.body, err)
	}
	if err = db.Create(&relayOriginalRow{ID: "broken", Key: "dummy", Name: "original.tcx", Type: "tcx"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, corrupted := range []bool{false, true} {
		s.archive = unavailableArchive{corrupted: corrupted}
		_, _, err = s.download(ctx, "broken")
		if err == nil {
			t.Fatal("unavailable or invalid archive was downloaded")
		}
	}
	legacy := t.TempDir()
	dir := filepath.Join(legacy, "uploads")
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "skip.tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "bad.json"), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = s.importLegacy(ctx, legacy); !errors.Is(err, errInvalidWorkout) {
		t.Fatalf("legacy import returned %v", err)
	}
	if err = s.importLegacy(ctx, filepath.Join(legacy, "missing")); err != nil {
		t.Fatal(err)
	}
	a, err := newAdmin(s, ManagementConfig{Origin: adminOrigin, TCXLimit: 8192}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.keys.sessions["authenticated"] = time.Now().Add(time.Hour)
	a.keys.flows["login"] = challenge{session: &webauthn.SessionData{}, until: time.Now().Add(time.Hour)}
	mux := http.NewServeMux()
	a.mount(mux)
	closeDB()
	for _, item := range []struct{ method, path string }{
		{"GET", "/admin/api/status"}, {"GET", "/admin/api/activities"}, {"GET", "/admin/api/files/broken"},
		{"DELETE", "/admin/api/activities/broken"}, {"POST", "/admin/api/login/begin"}, {"POST", "/admin/api/login/finish"},
		{"POST", "/admin/api/import/preview"}, {"POST", "/admin/api/import"},
	} {
		t.Run(item.path, func(t *testing.T) {
			ct, body := uploadForm(t, item.path, "valid.tcx", []byte(sampleTCX), "")
			req := httptest.NewRequest(item.method, item.path, body)
			req.Header.Set("Origin", adminOrigin)
			req.Header.Set("Content-Type", ct)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "authenticated"})
			req.AddCookie(&http.Cookie{Name: flowCookie, Value: "login"})
			resp := httptest.NewRecorder()
			mux.ServeHTTP(resp, req)
			if resp.Code != 503 {
				t.Fatalf("got %d after losing PG: %s", resp.Code, resp.Body)
			}
		})
	}
	cfg := testConfig(t)
	relayHandler := relayMux(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), s)
	resp := request(relayHandler, "GET", "/activities.json", cfg.ReadToken, "", nil)
	if resp.Code != 503 {
		t.Fatalf("failed snapshot read should be retryable: %d", resp.Code)
	}
}

func TestManagedStartupErrors(t *testing.T) {
	c := ManagementConfig{DatabaseURL: databaseForTest(t), Endpoint: "http://127.0.0.1:9", Bucket: "relay-test", AccessKey: "user", SecretKey: "secret"}
	cfg := testConfig(t)
	c.BootstrapToken = cfg.ReadToken
	if _, _, err := newManagedTest(t.Context(), cfg, c, slog.Default()); err == nil {
		t.Fatal("shared administrator token accepted")
	}
	c.BootstrapToken = ""
	c.Origin = "invalid"
	if _, _, err := newManagedTest(t.Context(), cfg, c, slog.Default()); err == nil {
		t.Fatal("invalid administrator origin was accepted")
	}
	c.DatabaseURL = "postgres://%zz"
	if _, _, err := newManagedTest(t.Context(), cfg, c, slog.Default()); err == nil {
		t.Fatal("invalid database URL was accepted")
	}
	cfg.MaxBodyBytes = 0
	if _, _, err := newManagedTest(t.Context(), cfg, c, slog.Default()); err == nil {
		t.Fatal("invalid core settings were accepted")
	}
}

func TestOpenSetupClosesAfterFirstPasskey(t *testing.T) {
	config, c, _ := managedForTest(t)
	c.OpenSetup, c.BootstrapToken, c.ImportLegacy = true, "", false
	h, closeDB, err := newManagedTest(t.Context(), config, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()

	send := func(method, path, host, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, adminOrigin+path, strings.NewReader(body))
		if host != "" {
			req.Host = host
		}
		if method == "POST" {
			req.Header.Set("Origin", adminOrigin)
			req.Header.Set("Content-Type", "application/json")
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	expect := func(r *httptest.ResponseRecorder, status int) {
		t.Helper()
		if r.Code != status {
			t.Fatalf("got %d, want %d: %s", r.Code, status, r.Body)
		}
	}
	expect(send("GET", "/admin/api/activities", "unexpected.example", ""), http.StatusMisdirectedRequest)
	expect(send("GET", "/admin/api/activities", "", ""), http.StatusOK)
	status := send("GET", "/admin/api/status", "", "")
	if !strings.Contains(status.Body.String(), `"signedIn":true`) {
		t.Fatalf("open setup must allow using the dashboard: %s", status.Body)
	}
	key := makeKey(t)
	authenticate := func(operation string) []*http.Cookie {
		t.Helper()
		begin := send("POST", "/admin/api/"+operation+"/begin", "", "")
		expect(begin, http.StatusOK)
		finish := send("POST", "/admin/api/"+operation+"/finish", "", string(keyReply(t, begin.Body.Bytes(), key, operation == "register")), begin.Result().Cookies()...)
		expect(finish, http.StatusNoContent)
		return finish.Result().Cookies()
	}
	session := authenticate("register")
	expect(send("GET", "/admin/api/activities", "", "", session...), http.StatusOK)
	expect(send("GET", "/admin/api/activities", "", ""), http.StatusUnauthorized)
	expect(send("POST", "/admin/api/register/begin", "", ""), http.StatusUnauthorized)
	session = authenticate("login")
	expect(send("GET", "/admin/api/activities", "", "", session...), http.StatusOK)
}

func TestLocalPasskeyOriginAndOpenSetup(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://example", "ADMIN_OPEN_SETUP": "true"}
	cfg, err := ManagementFromEnv(func(key string) string { return env[key] })
	if err != nil || !cfg.OpenSetup {
		t.Fatalf("open setup configuration: %+v (%v)", cfg, err)
	}
	cfg.Origin = "http://localhost:18080"
	keys, err := newPasskeys(nil, cfg)
	if err != nil || keys.engine.Config.RPOrigins[0] != cfg.Origin {
		t.Fatalf("could not create passkey options for localhost: %v", err)
	}
	env["ADMIN_OPEN_SETUP"] = "invalid"
	if _, err := ManagementFromEnv(func(key string) string { return env[key] }); err == nil {
		t.Fatal("invalid open setup configuration accepted")
	}
}

func newManagedTest(ctx context.Context, config Config, c ManagementConfig, logger *slog.Logger) (http.Handler, func(), error) {
	return newManaged(ctx, config, c, logger, false)
}
