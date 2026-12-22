package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/orangeboyChen/health-activity-relay/internal/mcpoauth"
	"github.com/orangeboyChen/health-activity-relay/internal/trainingmcp"
)

type workoutRoundTrip func(*http.Request) (*http.Response, error)

func (f workoutRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func exerciseEventRPC(t *testing.T, handler http.Handler, method, params string, bearer bool) map[string]json.RawMessage {
	t.Helper()
	req := httptest.NewRequest("POST", "https://relay.example/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer {
		req.Header.Set("Authorization", "Bearer synthetic")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	result := map[string]json.RawMessage{}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("%s: HTTP %d: %s", method, w.Code, w.Body.String())
	}
	return result
}

func eventTestHandler(e workoutEvents) http.Handler {
	tools := trainingmcp.NewHandler(mockTrainingRepository{}, slog.Default())
	return auth.RequireBearerToken(func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if token != "synthetic" {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: e.binding, Expiration: time.Now().Add(time.Hour), Extra: map[string]any{"grant": "test-grant"}}, nil
	}, nil)(e.wrap(tools))
}

func TestWorkoutEventsModernDiscovery(t *testing.T) {
	var logs bytes.Buffer
	e := workoutEvents{binding: "synthetic", logger: slog.New(slog.NewTextHandler(&logs, nil))}
	handler := eventTestHandler(e)
	request := func(method, params string) map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":"modern","method":%q,"params":%s}`, method, params)))
		req.Header.Set("Authorization", "Bearer synthetic")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var reply map[string]json.RawMessage
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || string(reply["id"]) != `"modern"` {
			t.Fatalf("%s: HTTP %d: %s", method, w.Code, w.Body.String())
		}
		return reply
	}
	const meta = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`
	discovery := request("server/discover", meta)
	var result struct {
		ResultType        string
		SupportedVersions []string
		Capabilities      map[string]json.RawMessage
		TTLMs             *int
		CacheScope        string
		Meta              map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(discovery["result"], &result); err != nil {
		t.Fatalf("discovery failed: %s", discovery)
	}
	if result.ResultType != "complete" || !slices.Contains(result.SupportedVersions, "2026-07-28") ||
		result.Capabilities["tools"] == nil || string(result.Capabilities["events"]) != "{}" ||
		result.TTLMs == nil || result.CacheScope != "private" || result.Meta["io.modelcontextprotocol/serverInfo"] == nil {
		t.Fatalf("invalid MCP 2.0 discovery: %s", discovery["result"])
	}
	if got := request("events/list", meta); !strings.Contains(string(got["result"]), workoutCreated) {
		t.Fatalf("missing workout event: %s", got)
	}
	if got := request("tools/list", meta); !strings.Contains(string(got["result"]), "get_activity") {
		t.Fatalf("missing training tools: %s", got)
	}
	// Reaching signing-secret validation proves valid modern protocol metadata
	// was accepted, without creating any subscription or contacting a callback.
	if got := request("events/subscribe", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"name":"workout.created","arguments":{},"delivery":{"mode":"webhook","url":"https://events.example.com/callback","secret":"invalid"}}`); !strings.Contains(string(got["error"]), "Invalid signing secret") {
		t.Fatalf("modern subscription parameters rejected before secret validation: %s", got)
	}
	if !strings.Contains(logs.String(), "method=server/discover http_status=200 advertised_events=true") {
		t.Fatal("missing modern discovery diagnostic")
	}
}

func TestWorkoutEventDiscoverAndCallbackPolicy(t *testing.T) {
	e := workoutEvents{host: "events.example.com", binding: "synthetic"}
	handler := eventTestHandler(e)
	found := exerciseEventRPC(t, handler, "initialize", `{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`, true)
	if raw := string(found["result"]); !strings.Contains(raw, `"events":{}`) || !strings.Contains(raw, `"tools"`) {
		t.Fatalf("invalid capabilities: %s", raw)
	}
	found = exerciseEventRPC(t, handler, "events/list", "{}", true)
	if raw := string(found["result"]); !strings.Contains(raw, workoutCreated) || !strings.Contains(raw, "activity_id") || !strings.Contains(raw, "kinds") {
		t.Fatalf("invalid catalog: %s", raw)
	}
	found = exerciseEventRPC(t, handler, "tools/list", "{}", true)
	if !strings.Contains(string(found["result"]), "get_activity") {
		t.Fatal("training tools lost")
	}
	found = exerciseEventRPC(t, handler, "events/subscribe", `{"name":"workout.created","delivery":{"mode":"webhook","url":"https://other.example/a"}}`, true)
	if !strings.Contains(string(found["error"]), "-32602") {
		t.Fatalf("wrong callback accepted: %s", found)
	}
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader("{}"))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("anonymous status %d", w.Code)
	}
	for _, raw := range []string{"http://events.example.com/a", "https://events.example.com:443/a", "https://other.example/a", "https://user@events.example.com/a", "https://events.example.com/a#fragment"} {
		if e.allowedCallback(raw) {
			t.Fatalf("allowed %s", raw)
		}
	}
	if !validWorkoutCallbackHost(e.host) || validWorkoutCallbackHost("https://events.example.com") || !e.allowedCallback("https://events.example.com/c/123") {
		t.Fatal("callback configuration check failed")
	}
	for _, ip := range []string{"10.1.2.3", "100.64.0.1", "127.0.0.1", "192.0.2.1", "169.254.169.254", "::1", "::ffff:10.1.2.3", "2002:0a01:0203::", "fc00::1"} {
		if publicCallbackIP(netip.MustParseAddr(ip)) {
			t.Fatalf("accepted nonpublic IP %s", ip)
		}
	}
	if !publicCallbackIP(netip.MustParseAddr("1.1.1.1")) || !publicCallbackIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("public IP blocked")
	}
}

func TestWorkoutEventSignedTransport(t *testing.T) {
	secret := []byte("test key only 012345678901234567890")
	e := workoutEvents{host: "events.example.com", client: &http.Client{Transport: workoutRoundTrip(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		id, stamp := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp")
		mac := hmac.New(sha256.New, secret)
		_, _ = fmt.Fprintf(mac, "%s.%s.%s", id, stamp, raw)
		if id != "msg_test" || stamp == "" || r.Header.Get("X-MCP-Subscription-Id") != "sub_test" || r.Header.Get("webhook-signature") != "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
			t.Fatal("invalid webhook signature or headers")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"challenge":"challenge"}`))}, nil
	})}}
	code, challenge, outcome, _ := e.post(t.Context(), workoutSubscription{ID: "sub_test", URL: "https://events.example.com/test", Secret: secret}, "msg_test", []byte(`{"type":"verification","challenge":"challenge"}`), true)
	if code != 200 || challenge != "challenge" || outcome != "success" {
		t.Fatal("challenge not returned")
	}
}

func TestWorkoutCallbackOutcomeDiagnostics(t *testing.T) {
	sub := workoutSubscription{URL: "https://events.example.com/private-path", Secret: make([]byte, 32), ID: "private-id"}
	for _, tc := range []struct {
		name         string
		transportErr error
		status       int
		body         string
		want         string
	}{
		{"DNS", &net.DNSError{Err: "lookup failed", Name: "private-host"}, 0, "", "dns_error"},
		{"nonpublic", errCallbackNonPublic, 0, "", "non_public_address"},
		{"no addresses", errCallbackNoAddresses, 0, "", "dns_no_addresses"},
		{"connect", errCallbackConnection, 0, "", "connect_error"},
		{"timeout", context.DeadlineExceeded, 0, "", "timeout"},
		{"cancel", context.Canceled, 0, "", "canceled"},
		{"TLS certificate", &tls.CertificateVerificationError{Err: errors.New("private-certificate")}, 0, "", "tls_certificate_error"},
		{"generic", errors.New("private-transport"), 0, "", "transport_error"},
		{"HTTP error", nil, 403, "private-response", "http_error"},
		{"oversized", nil, 200, strings.Repeat("x", 4097), "response_too_large"},
		{"bad JSON", nil, 200, "private-response", "invalid_challenge_response"},
		{"empty", nil, 200, `{}`, "invalid_challenge_response"},
		{"valid", nil, 200, `{"challenge":"private-challenge"}`, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			e := workoutEvents{logger: slog.New(slog.NewTextHandler(&logs, nil)), client: &http.Client{Transport: workoutRoundTrip(func(*http.Request) (*http.Response, error) {
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			status, _, outcome, detail := e.post(t.Context(), sub, "private-event", nil, true)
			if status != tc.status || outcome != tc.want {
				t.Fatalf("got status %d outcome %q; want %d %q", status, outcome, tc.status, tc.want)
			}
			e.logCallback(t.Context(), "verification", status, outcome, detail, time.Millisecond)
			if strings.Contains(logs.String(), sub.URL) || strings.Contains(logs.String(), sub.ID) || strings.Contains(logs.String(), "private-event") || strings.Contains(logs.String(), "private-challenge") || !strings.Contains(logs.String(), "outcome="+tc.want) {
				t.Fatalf("invalid redacted diagnostic: %s", logs.String())
			}
		})
	}
}

func TestWorkoutCallbackErrorDetailRedactsSecrets(t *testing.T) {
	sub := workoutSubscription{URL: "https://events.example.com/private-path?token=query-private", ID: "sub_private-id", Secret: []byte("synthetic signing key for test only")}
	challenge := "private-challenge"
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	e := workoutEvents{client: &http.Client{Transport: workoutRoundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": "signature invalid " + sub.URL + " " + sub.ID + " " + challenge + " " + r.Header.Get("webhook-signature") + " whsec_" + base64.StdEncoding.EncodeToString(sub.Secret) + " query-private Bearer another-token"}})
		return &http.Response{StatusCode: 401, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}}
	code, _, outcome, detail := e.post(t.Context(), sub, "evt_private-id", body, true)
	if code != 401 || outcome != "http_error" || !strings.Contains(detail, "signature invalid") {
		t.Fatalf("missing error detail: %s", detail)
	}
	for _, secret := range []string{sub.URL, sub.ID, challenge, "query-private", "another-token", base64.StdEncoding.EncodeToString(sub.Secret)} {
		if strings.Contains(detail, secret) {
			t.Fatalf("secret leaked in callback diagnostic")
		}
	}
	// DNS/connection errors retain the underlying reason, but not the URL.
	e.client.Transport = workoutRoundTrip(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial TCP: connection refused at %s", r.URL)
	})
	_, _, _, detail = e.post(t.Context(), sub, "evt_private", body, true)
	if !strings.Contains(detail, "connection refused") || strings.Contains(detail, sub.URL) || strings.Contains(detail, "query-private") {
		t.Fatalf("bad transport detail: %s", detail)
	}
}

type workoutTestArchive struct {
	files map[string][]byte
}

func (a workoutTestArchive) put(_ context.Context, key string, content []byte) error {
	a.files[key] = bytes.Clone(content)
	return nil
}
func (a workoutTestArchive) get(_ context.Context, key string) (io.ReadCloser, error) {
	if raw, ok := a.files[key]; ok {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	return nil, fmt.Errorf("synthetic archive missing")
}

func (a workoutTestArchive) exists(_ context.Context, key string) (bool, error) {
	_, ok := a.files[key]
	return ok, nil
}
func (a workoutTestArchive) remove(_ context.Context, key string) error {
	delete(a.files, key)
	return nil
}

func TestManagedWorkoutEventLifecycle(t *testing.T) {
	db, closeDB, err := openPostgres(t.Context(), databaseForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	if err := db.Create(&mcpoauth.Grant{Hash: "test-grant", Binding: "test-binding", Kind: "active", ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	var sent []string
	var attempts []string
	verifyCount := 0
	failNext := true
	e := workoutEvents{db: db, binding: "test-binding", logger: slog.Default(), client: &http.Client{Transport: workoutRoundTrip(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		body, status := "{}", 204
		if len(fields["challenge"]) != 0 {
			verifyCount++
			body = fmt.Sprintf(`{"challenge":%s}`, fields["challenge"])
			status = 200
		} else {
			attempts = append(attempts, r.Header.Get("webhook-id"))
			if failNext {
				failNext = false
				status = 503
			} else {
				sent = append(sent, string(fields["data"]))
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	handler := eventTestHandler(e)
	secret := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	send := func(method, kinds, path string) map[string]json.RawMessage {
		t.Helper()
		return exerciseEventRPC(t, handler, method, fmt.Sprintf(`{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"workout.created","arguments":%s,"maxAgeMs":0,"delivery":{"mode":"webhook","url":"https://events.example.com/%s","secret":%q}}`, kinds, path, secret), true)
	}
	for i := 0; i < 2; i++ {
		if res := send("events/subscribe", "{}", "all"); res["result"] == nil {
			t.Fatalf("subscribe: %s", res)
		}
	}
	if res := send("events/subscribe", `{"kinds":["run"]}`, "run"); res["result"] == nil {
		t.Fatalf("subscribe: %s", res)
	}
	if verifyCount != 2 {
		t.Fatalf("duplicate verification %d", verifyCount)
	}
	store := postgresStore{db: db, archive: workoutTestArchive{files: make(map[string][]byte)}, events: &e}
	ingest := func(id, name string, stamp time.Time) {
		t.Helper()
		upload := fmt.Sprintf(`{"data":{"workouts":[{"id":%q,"name":%q,"start":%q,"duration":1200,"distance":{"qty":3,"units":"km"}}]}}`, id, name, stamp.UTC().Format(time.RFC3339))
		if err := store.ingestBody(t.Context(), []byte(upload)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Truncate(time.Second)
	ingest("synthetic-strength", "Traditional Strength Training", now)
	ingest("synthetic-strength", "Traditional Strength Training", now)
	ingest("old", "Traditional Strength Training", now.Add(-72*time.Hour))
	workout, err := (trainingMCPStore{store, 1 << 20, 1 << 20}).GetActivity(t.Context(), trainingmcp.ActivityInput{ActivityID: "synthetic-strength"})
	if err != nil || workout.Kind != "strength" {
		t.Fatalf("cannot read saved workout: %+v %v", workout, err)
	}
	// Simulates a restarted worker using the same database; retries retain IDs.
	restarted := e
	deliver := func(want bool) {
		t.Helper()
		if ok, err := restarted.deliver(t.Context()); err != nil || ok != want {
			t.Fatalf("deliver %v, %v", ok, err)
		}
	}
	deliver(true)
	deliver(false)
	if err := db.Model(&workoutDelivery{}).Where("attempts = 1").Update("next_attempt", now.Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	deliver(true)
	deliver(false)
	if len(attempts) != 2 || attempts[0] != attempts[1] || len(sent) != 1 || sent[0] != `{"activity_id":"synthetic-strength","kind":"strength"}` {
		t.Fatalf("incorrect sends: %v %v", attempts, sent)
	}
	for i := 0; i < 2; i++ {
		res := exerciseEventRPC(t, handler, "events/unsubscribe", `{"name":"workout.created","arguments":{},"delivery":{"url":"https://events.example.com/all"}}`, true)
		if res["result"] == nil {
			t.Fatalf("unsubscribe: %s", res)
		}
	}
	ingest("unsubscribed-strength", "Traditional Strength Training", now.Add(-time.Minute))
	deliver(false)
	ingest("synthetic-run", "Running", now.Add(-2*time.Minute))
	deliver(true)
	if len(sent) != 2 || !strings.Contains(sent[1], `"kind":"run"`) {
		t.Fatalf("missing run: %v", sent)
	}
	if err := db.Delete(&mcpoauth.Grant{Hash: "test-grant"}).Error; err != nil {
		t.Fatal(err)
	}
	ingest("revoked-run", "Running", now.Add(-3*time.Minute))
	deliver(false)
	if err := e.pruneSubscriptions(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := db.Model(&workoutSubscription{}).Count(&left).Error; err != nil || left != 0 {
		t.Fatalf("revoked subscription retained: %d %v", left, err)
	}
}

func TestWorkoutCallbackDialPinsTheValidatedAddress(t *testing.T) {
	var resolutions int
	var dialed []string
	ip1 := netip.MustParseAddr("1.1.1.1")
	ip2 := netip.MustParseAddr("2606:4700:4700::1111")
	private := netip.MustParseAddr("10.0.1.2")
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	dial := workoutCallbackDial(func(_ context.Context, network, host string) ([]netip.Addr, error) {
		resolutions++
		if network != "ip" {
			t.Fatalf("unexpected resolver network %s", network)
		}
		switch host {
		case "mixed.example":
			return []netip.Addr{ip1, private}, nil
		case "public.example":
			return []netip.Addr{ip1, ip2}, nil
		case "unreachable.example":
			return []netip.Addr{ip1}, nil
		case "empty.example":
			return nil, nil
		default:
			return nil, errors.New("DNS failure")
		}
	}, func(_ context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			t.Fatalf("unexpected transport %s", network)
		}
		dialed = append(dialed, address)
		if address == "[2606:4700:4700::1111]:443" {
			return a, nil
		}
		return nil, errors.New("connection failed")
	}, nil)
	for _, tc := range []struct{ address, outcome string }{
		{"invalid", "transport_error"}, {"mixed.example:443", "non_public_address"}, {"missing.example:443", "dns_error"}, {"empty.example:443", "dns_no_addresses"},
	} {
		if conn, err := dial(t.Context(), "tcp", tc.address); err == nil || conn != nil || workoutCallbackOutcome(err) != tc.outcome {
			t.Fatalf("unexpected dial to %s: %v", tc.address, err)
		}
	}
	if resolutions != 3 || len(dialed) != 0 {
		t.Fatalf("unsafe attempt: %d %v", resolutions, dialed)
	}
	if conn, err := dial(t.Context(), "tcp", "public.example:443"); err != nil || conn != a || strings.Join(dialed, ",") != "1.1.1.1:443,[2606:4700:4700::1111]:443" {
		t.Fatalf("did not pin known address: %v %v", dialed, err)
	}
	if _, err := dial(t.Context(), "tcp", "unreachable.example:443"); err == nil {
		t.Fatal("unreachable destination returned success")
	}
	req := httptest.NewRequest("GET", "https://events.example.com", nil)
	if err := workoutWebhookClient(nil).CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("redirects must not be followed")
	}
}

func TestWorkoutCallbackAllowedCIDRs(t *testing.T) {
	allowed, err := parseWorkoutCallbackCIDRs("198.18.0.0/15, 10.99.0.0/24, fd42::/64, ::ffff:172.20.0.0/112")
	if err != nil || len(allowed) != 4 {
		t.Fatalf("parse CIDRs: %v %v", allowed, err)
	}
	for _, raw := range []string{"", "   "} {
		if p, err := parseWorkoutCallbackCIDRs(raw); err != nil || len(p) != 0 {
			t.Fatalf("empty config: %v %v", p, err)
		}
	}
	for _, raw := range []string{"198.18.0.0/33", "not-cidr", "198.18.0.0/15,", "::ffff:198.18.0.0/80"} {
		if _, err := parseWorkoutCallbackCIDRs(raw); err == nil {
			t.Fatalf("invalid CIDR accepted: %s", raw)
		}
	}
	for _, ip := range []string{"10.99.0.17", "fd42::abcd", "172.20.1.1", "::ffff:172.20.1.1"} {
		addr := netip.MustParseAddr(ip)
		if workoutCallbackIPAllowed(addr, nil) || !workoutCallbackIPAllowed(addr, allowed) {
			t.Fatalf("explicit CIDR not respected: %s", ip)
		}
	}
	fake := netip.MustParseAddr("198.18.31.93")
	for _, ip := range []string{"198.18.0.0", "198.18.31.93", "198.19.255.255", "::ffff:198.18.31.93"} {
		addr := netip.MustParseAddr(ip)
		if workoutCallbackIPAllowed(addr, nil) || !workoutCallbackIPAllowed(addr, allowed) {
			t.Fatalf("Fake-IP must require explicit opt-in: %s", ip)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fc00::1", "198.51.100.1"} {
		if workoutCallbackIPAllowed(netip.MustParseAddr(ip), allowed) {
			t.Fatalf("unexpected private/reserved address allowed: %s", ip)
		}
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	var dialed []string
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "mixed.example" {
			return []netip.Addr{fake, netip.MustParseAddr("192.168.0.1")}, nil
		}
		return []netip.Addr{fake}, nil
	}
	connect := func(_ context.Context, _, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return a, nil
	}
	if _, err := workoutCallbackDial(lookup, connect, nil)(t.Context(), "tcp", "events.example:443"); !errors.Is(err, errCallbackNonPublic) || len(dialed) != 0 {
		t.Fatalf("default accepted Fake-IP: %v %v", dialed, err)
	}
	dial := workoutCallbackDial(lookup, connect, allowed)
	if _, err := dial(t.Context(), "tcp", "mixed.example:443"); !errors.Is(err, errCallbackNonPublic) || len(dialed) != 0 {
		t.Fatalf("mixed private result accepted: %v %v", dialed, err)
	}
	if conn, err := dial(t.Context(), "tcp", "events.example:443"); err != nil || conn != a || len(dialed) != 1 || dialed[0] != "198.18.31.93:443" {
		t.Fatalf("trusted Fake-IP was not dialed as returned: %v %v", dialed, err)
	}
	if err := workoutWebhookClient(allowed).CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("Fake-IP mode must still block redirects")
	}
}

func TestWorkoutSubscriptionRejectsInvalidParameters(t *testing.T) {
	e := workoutEvents{binding: "test-binding", host: "events.example.com"}
	for _, args := range []string{
		`{"name":"unknown","delivery":{"mode":"webhook","url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","arguments":{"kinds":[""]},"delivery":{"mode":"webhook","url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","arguments":{"kinds":["UPPER"]},"delivery":{"mode":"webhook","url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","delivery":{"mode":"poll","url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","delivery":{"url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","cursor":"not-implemented","delivery":{"mode":"webhook","url":"https://events.example.com/a"}}`,
		`{"name":"workout.created","delivery":{"mode":"webhook","url":"https://events.example.com/a","secret":"invalid"}}`,
	} {
		if _, code, _ := e.request(t.Context(), "synthetic-grant", "events/subscribe", json.RawMessage(args)); code != -32602 {
			t.Fatalf("got %d, want invalid parameters", code)
		}
	}
	if _, code, _ := e.request(t.Context(), "", "events/list", nil); code != -32603 {
		t.Fatal("unauthenticated event accepted")
	}
	bad := workoutSubscription{URL: "https://not-allowlisted.example/test"}
	if status, _, _, _ := e.post(t.Context(), bad, "synthetic", nil, false); status != 403 {
		t.Fatalf("callback bypassed allowlist: %d", status)
	}
	e.client = &http.Client{Transport: workoutRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })}
	bad.URL = "https://events.example.com/a"
	bad.Secret = make([]byte, 32)
	if status, _, _, _ := e.post(t.Context(), bad, "synthetic", nil, false); status != 0 {
		t.Fatalf("transport error acknowledged: %d", status)
	}
}

func TestWorkoutEventsCallbackHostIsOptional(t *testing.T) {
	e := workoutEvents{}
	for _, target := range []string{"https://first.example/hook", "https://different.example/events?t=opaque"} {
		if !e.allowedCallback(target) {
			t.Fatalf("well-formed callback rejected without an allowlist: %s", target)
		}
	}
	for _, target := range []string{"http://first.example/hook", "https://first.example:8443/hook", "https://localhost/hook", "https://192.168.1.1/hook", "https://first..example/hook", "https://-bad.example/hook", "https://first.example:/hook", "https://first.example/hook#fragment"} {
		if e.allowedCallback(target) {
			t.Fatalf("invalid callback URL accepted: %s", target)
		}
	}
	e.host = "first.example"
	if !e.allowedCallback("https://First.Example/hook") || e.allowedCallback("https://different.example/hook") {
		t.Fatal("optional hostname restriction not enforced")
	}
}

func TestWorkoutEventsEnablementStillRequiresManagedOAuth(t *testing.T) {
	env := map[string]string{"MCP_EVENTS_ENABLED": "true"}
	read := func(key string) string { return env[key] }
	if _, err := ManagementFromEnv(read); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("events accepted standalone mode: %v", err)
	}
	config := testConfig(t)
	env["DATABASE_URL"] = "unused"
	env["ADMIN_ORIGIN"] = adminOrigin
	env["MCP_EVENTS_ALLOWED_CIDRS"] = "198.18.0.0/15, 10.99.0.0/24"
	management, err := ManagementFromEnv(read)
	if err != nil || !management.WorkoutEventsEnabled || len(management.WorkoutEventsAllowedCIDRs) != 2 || management.WorkoutEventsHost != "" {
		t.Fatalf("events flag not loaded: %v", err)
	}
	if _, _, err := newManaged(t.Context(), config, management, slog.Default(), false); err == nil || !strings.Contains(err.Error(), "events require OAuth") {
		t.Fatalf("events accepted anonymous mode: %v", err)
	}
	fixture := newOAuthFixture(t)
	management.MCP = fixture.config
	management.MCPPublicOrigin = publicMCPOrigin
	management.WorkoutEventsHost = "https://invalid.example"
	if _, _, err := newManaged(t.Context(), config, management, slog.Default(), false); err == nil || !strings.Contains(err.Error(), "exact HTTPS callback hostname") {
		t.Fatalf("invalid optional host accepted: %v", err)
	}
}

func TestWorkoutEventNegotiationLogsOnlyMethodsAndOutcomes(t *testing.T) {
	var logs bytes.Buffer
	e := workoutEvents{binding: "test", logger: slog.New(slog.NewTextHandler(&logs, nil))}
	handler := eventTestHandler(e)
	exerciseEventRPC(t, handler, "initialize", `{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"private-client-info","version":"1"}}`, true)
	exerciseEventRPC(t, handler, "events/list", "{}", true)
	exerciseEventRPC(t, handler, "events/subscribe", `{"name":"workout.created","delivery":{"mode":"webhook","url":"https://localhost/private-callback","secret":"private-secret"}}`, true)
	got := logs.String()
	for _, wanted := range []string{"method=initialize http_status=200 advertised_events=true", "method=events/list rpc_code=0", "method=events/subscribe rpc_code=-32602"} {
		if !strings.Contains(got, wanted) {
			t.Fatalf("missing diagnostic %q: %s", wanted, got)
		}
	}
	if strings.Contains(got, "private-") {
		t.Fatalf("logged a request field: %s", got)
	}
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"events/list","params":{}}`))
	req.Header.Set("Authorization", "Bearer synthetic")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 415 || !strings.Contains(logs.String(), "method=events/list http_status=415") {
		t.Fatalf("unsupported media type not logged")
	}
}
