package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/orangeboyChen/health-activity-relay/internal/mcpsidecar"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const workoutCreated = "workout.created"

type workoutSubscription struct {
	ID        string `gorm:"primaryKey"`
	Binding   string
	GrantHash string
	URL       string
	Secret    []byte
	Kinds     string
	Expires   time.Time
}

func (workoutSubscription) TableName() string { return "relay_workout_subscriptions" }

type workoutDelivery struct {
	SubscriptionID string `gorm:"primaryKey"`
	ActivityID     string `gorm:"primaryKey"`
	EventID        string
	Kind           string
	Occurred       time.Time
	NextAttempt    time.Time `gorm:"index"`
	Attempts       int
}

func (workoutDelivery) TableName() string { return "relay_workout_deliveries" }

type workoutEvents struct {
	db         *gorm.DB
	binding    string
	host       string
	client     *http.Client
	logger     *slog.Logger
	grantCheck func(context.Context, string) (bool, error)
}

var publicIPv6 = netip.MustParsePrefix("2000::/3")

var excludedCallbackIPs = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func publicCallbackIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || publicIPv6.Contains(ip)) && !slices.ContainsFunc(excludedCallbackIPs, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// Explicit CIDRs are additional operator-trusted destinations, including
// synthetic addresses used by a transparent proxy. The normal public policy
// still applies to every address that does not match a configured prefix.
func workoutCallbackIPAllowed(ip netip.Addr, allowed []netip.Prefix) bool {
	ip = ip.Unmap()
	return publicCallbackIP(ip) || slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func parseWorkoutCallbackCIDRs(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, fmt.Errorf("MCP_EVENTS_ALLOWED_CIDRS contains an invalid CIDR %q", strings.TrimSpace(item))
		}
		// Match the same unmapped IP representation used by the dialer.
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				return nil, errors.New("MCP_EVENTS_ALLOWED_CIDRS contains an ambiguous IPv4-mapped IPv6 CIDR")
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		prefixes = append(prefixes, p.Masked())
	}
	return prefixes, nil
}

func workoutWebhookClient(allowed []netip.Prefix) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     30 * time.Second,
		DialContext:         workoutCallbackDial(net.DefaultResolver.LookupNetIP, dialer.DialContext, allowed),
	}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var (
	errCallbackDNS         = errors.New("callback DNS resolution failed")
	errCallbackNoAddresses = errors.New("callback hostname has no addresses")
	errCallbackNonPublic   = errors.New("callback address not public")
	errCallbackConnection  = errors.New("callback connection failed")
)

// Keep transport causes for classification only. Never log the raw error:
// url.Error, DNS and TLS errors can contain callback hostnames or URLs.
func workoutCallbackOutcome(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	var tlsErr *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errCallbackNonPublic):
		return "non_public_address"
	case errors.Is(err, errCallbackNoAddresses):
		return "dns_no_addresses"
	case errors.Is(err, errCallbackDNS) || errors.As(err, &dnsErr):
		return "dns_error"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &tlsErr):
		return "tls_certificate_error"
	case errors.Is(err, errCallbackConnection):
		return "connect_error"
	default:
		return "transport_error"
	}
}

func workoutCallbackDial(lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error), allowed []netip.Prefix) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil {
			return nil, errors.Join(errCallbackDNS, err)
		}
		if len(ips) == 0 {
			return nil, errCallbackNoAddresses
		}
		for _, ip := range ips {
			if !workoutCallbackIPAllowed(ip, allowed) {
				return nil, fmt.Errorf("%w: resolver returned %s", errCallbackNonPublic, ip)
			}
		}
		var failures []error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			failures = append(failures, err)
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.Join(append([]error{errCallbackConnection}, failures...)...)
	}
}

var callbackHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

func validWorkoutCallbackHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || !callbackHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
	}
	return true
}
func (e workoutEvents) allowedCallback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && validWorkoutCallbackHost(u.Hostname()) && u.Port() == "" && u.Host == u.Hostname() &&
		(e.host == "" || strings.EqualFold(u.Hostname(), e.host)) &&
		u.User == nil && u.Fragment == "" && u.Path != "" && !strings.Contains(raw, "#")
}

type workoutEventParams struct {
	Meta      map[string]json.RawMessage `json:"_meta,omitempty"` // MCP 2.0 request metadata, not subscription identity.
	Name      string
	Arguments struct{ Kinds []string }
	Delivery  struct{ Mode, URL, Secret string }
	TTL       *int64 `json:"ttlMs"`
	MaxAge    *int64 `json:"maxAgeMs"` // Accepted but unused: workout.created does not support replay.
	Cursor    *string
}

func (p *workoutEventParams) canonical(unsubscribe bool) bool {
	validMode := p.Delivery.Mode == "webhook" || (unsubscribe && p.Delivery.Mode == "")
	if p.Name != workoutCreated || !validMode || len(p.Arguments.Kinds) > 64 || p.Cursor != nil {
		return false
	}
	for _, kind := range p.Arguments.Kinds {
		if kind == "" || len(kind) > 64 || strings.ContainsFunc(kind, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) {
			return false
		}
	}
	slices.Sort(p.Arguments.Kinds)
	p.Arguments.Kinds = slices.Compact(p.Arguments.Kinds)
	return true
}

var workoutDefinition = json.RawMessage(`{"events":[{"name":"workout.created","description":"A new workout of any sport was saved in Health Activity Relay. Read the activity by ID for details.","delivery":["webhook"],"inputSchema":{"type":"object","properties":{"kinds":{"type":"array","items":{"type":"string"},"description":"Optional Relay sport types (such as run, ride or strength). Omit for all sports."}},"additionalProperties":false},"payloadSchema":{"type":"object","properties":{"activity_id":{"type":"string"},"kind":{"type":"string"}},"required":["activity_id","kind"],"additionalProperties":false}}]}`)

// The current SDK does not expose this draft capability. Adapt only the
// stateless JSON discovery responses and handle the three draft methods here.
type eventResponse struct {
	header http.Header
	bytes.Buffer
	status int
}

func (w *eventResponse) Header() http.Header    { return w.header }
func (w *eventResponse) WriteHeader(status int) { w.status = status }

func (e workoutEvents) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := auth.TokenInfoFromContext(r.Context())
		sidecarGrant := mcpsidecar.GrantFromContext(r.Context())
		if r.Method != "POST" || r.Header.Get("Origin") != "" ||
			(sidecarGrant == "" && (token == nil || token.UserID != e.binding)) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "invalid MCP request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var rpc struct {
			JSONRPC    string
			Method     string
			ID, Params json.RawMessage
		}
		if json.Unmarshal(body, &rpc) != nil || rpc.JSONRPC != "2.0" || len(rpc.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		switch rpc.Method {
		case "initialize", "server/discover":
			response := &eventResponse{header: make(http.Header), status: 200}
			next.ServeHTTP(response, r)
			raw := response.Bytes()
			var discovery struct {
				JSONRPC string                     `json:"jsonrpc"`
				ID      json.RawMessage            `json:"id"`
				Result  map[string]json.RawMessage `json:"result"`
			}
			var caps map[string]json.RawMessage
			advertised := false
			if response.status == 200 && json.Unmarshal(raw, &discovery) == nil &&
				json.Unmarshal(discovery.Result["capabilities"], &caps) == nil && caps != nil {
				caps["events"] = json.RawMessage("{}")
				discovery.Result["capabilities"], _ = json.Marshal(caps)
				if rpc.Method == "server/discover" {
					// The added capability is specific to this authenticated principal.
					discovery.Result["cacheScope"] = json.RawMessage(`"private"`)
				}
				raw, _ = json.Marshal(discovery)
				response.header.Del("Content-Length")
				advertised = true
			}
			e.logDiscovery(r.Context(), rpc.Method, "http_status", response.status, "advertised_events", advertised)
			for k, values := range response.header {
				w.Header()[k] = values
			}
			w.WriteHeader(response.status)
			_, _ = w.Write(raw)
		case "events/list", "events/subscribe", "events/unsubscribe":
			media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if media != "application/json" {
				e.logDiscovery(r.Context(), rpc.Method, "http_status", http.StatusUnsupportedMediaType)
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
			grant := sidecarGrant
			if grant == "" {
				grant, _ = token.Extra["grant"].(string)
			}
			result, code, reason := e.request(r.Context(), grant, rpc.Method, rpc.Params)
			e.logDiscovery(r.Context(), rpc.Method, "rpc_code", code)
			reply := map[string]any{"jsonrpc": "2.0", "id": rpc.ID}
			if code == 0 {
				reply["result"] = result
			} else {
				reply["error"] = map[string]any{"code": code, "message": reason}
				if code == -32015 {
					reply["error"].(map[string]any)["data"] = map[string]string{"reason": "challenge_failed"}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// Log server-owned method names and outcomes only, never request fields.
func (e workoutEvents) logDiscovery(ctx context.Context, method string, fields ...any) {
	if e.logger != nil {
		e.logger.InfoContext(ctx, "MCP workout event negotiation", append([]any{"method", method}, fields...)...)
	}
}

func (e workoutEvents) request(ctx context.Context, grant, method string, raw json.RawMessage) (any, int, string) {
	if grant == "" {
		return nil, -32603, "Authentication required"
	}
	if method == "events/list" {
		return workoutDefinition, 0, ""
	}
	if e.grantCheck != nil {
		active, err := e.grantCheck(ctx, grant)
		if err != nil {
			return nil, -32603, "Grant status unavailable"
		}
		if !active {
			return nil, -32603, "Authentication required"
		}
	}
	var p workoutEventParams
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	unsubscribe := method == "events/unsubscribe"
	if decoder.Decode(&p) != nil || !p.canonical(unsubscribe) || !e.allowedCallback(p.Delivery.URL) {
		return nil, -32602, "Invalid workout event parameters or callback"
	}
	kinds := strings.Join(p.Arguments.Kinds, ",")
	sum := sha256.Sum256([]byte(strings.Join([]string{grant, workoutCreated, p.Delivery.URL, kinds}, "\x00")))
	id := "sub_" + hex.EncodeToString(sum[:])
	if unsubscribe {
		if e.db.WithContext(ctx).Delete(&workoutSubscription{ID: id}).Error != nil {
			return nil, -32603, "Subscription storage unavailable"
		}
		return struct{}{}, 0, ""
	}
	secret, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(p.Delivery.Secret, "whsec_"))
	if !strings.HasPrefix(p.Delivery.Secret, "whsec_") || err != nil || len(secret) < 24 || len(secret) > 64 || (p.TTL != nil && *p.TTL <= 0) {
		return nil, -32602, "Invalid signing secret or subscription lifetime"
	}
	ttl := 24 * time.Hour
	if p.TTL != nil && *p.TTL < ttl.Milliseconds() {
		ttl = time.Duration(*p.TTL) * time.Millisecond
	}
	sub := workoutSubscription{ID: id, Binding: e.binding, GrantHash: grant, URL: p.Delivery.URL, Secret: secret, Kinds: kinds}
	var existing workoutSubscription
	found := e.db.WithContext(ctx).Take(&existing, "id = ?", id).Error
	if found != nil && !errors.Is(found, gorm.ErrRecordNotFound) {
		return nil, -32603, "Subscription storage unavailable"
	}
	if found != nil || !time.Now().Before(existing.Expires) || !hmac.Equal(existing.Secret, secret) {
		challenge := rand.Text()
		body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
		start := time.Now()
		code, ack, outcome, detail := e.post(ctx, sub, "msg_verification_"+rand.Text(), body, true)
		verified := code >= 200 && code < 300 && hmac.Equal([]byte(challenge), []byte(ack))
		if outcome == "success" && !verified {
			outcome = "challenge_mismatch"
			detail = "callback returned a different challenge"
		}
		e.logCallback(ctx, "verification", code, outcome, detail, time.Since(start))
		if !verified {
			return nil, -32015, "Callback verification failed"
		}
	}
	sub.Expires = time.Now().Add(ttl).UTC()
	err = e.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&sub).Error
	if err != nil {
		return nil, -32603, "Subscription storage unavailable"
	}
	return map[string]any{"id": id, "refreshBefore": sub.Expires, "cursor": nil, "truncated": false}, 0, ""
}

// Log a bounded, sanitized diagnostic, not raw request/response bodies,
// signed challenges, webhook credentials or callback URLs.
func (e workoutEvents) logCallback(ctx context.Context, phase string, status int, outcome, detail string, duration time.Duration) {
	if e.logger != nil {
		attrs := []any{"phase", phase, "http_status", status, "outcome", outcome, "duration_ms", duration.Milliseconds()}
		if detail != "" {
			attrs = append(attrs, "error_detail", detail)
		}
		e.logger.InfoContext(ctx, "MCP workout event callback", attrs...)
	}
}

var callbackDiagnosticURL = regexp.MustCompile(`(?i)https?://[^\s"<>]+`)
var callbackDiagnosticCredential = regexp.MustCompile(`(?i)(whsec_[A-Za-z0-9_+/=-]+|bearer[ \t]+[A-Za-z0-9_./+~=-]+)`)

// redactCallbackDetail is applied prior to truncation, so no partial secret
// is retained at the truncation boundary. Strip known credential values even
// if a remote error echoes them without the usual header/field name.
func redactCallbackDetail(detail string, sub workoutSubscription, id, signature, challenge string) string {
	values := []string{sub.URL, sub.ID, sub.GrantHash, id, signature, strings.TrimPrefix(signature, "v1,"), challenge}
	if len(sub.Secret) > 0 {
		values = append(values, base64.StdEncoding.EncodeToString(sub.Secret), base64.RawStdEncoding.EncodeToString(sub.Secret),
			base64.URLEncoding.EncodeToString(sub.Secret), base64.RawURLEncoding.EncodeToString(sub.Secret), hex.EncodeToString(sub.Secret))
	}
	if u, err := url.Parse(sub.URL); err == nil {
		values = append(values, u.Hostname())
		if len(u.Path) >= 8 {
			values = append(values, u.Path, u.EscapedPath(), strings.TrimPrefix(u.Path, "/"))
		}
		for _, vs := range u.Query() {
			for _, v := range vs {
				values = append(values, v, url.QueryEscape(v))
			}
		}
	}
	// Replace the longest values first to avoid exposing overlapping secrets.
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		if v != "" {
			detail = strings.ReplaceAll(detail, v, "[redacted]")
		}
	}
	detail = callbackDiagnosticURL.ReplaceAllString(detail, "[redacted-url]")
	detail = callbackDiagnosticCredential.ReplaceAllString(detail, "[redacted-credential]")
	detail = strings.Join(strings.Fields(detail), " ")
	runes := []rune(detail)
	if len(runes) > 400 {
		detail = string(runes[:400]) + "…"
	}
	return detail
}

// Extract a small error message from the receiver, not the full body. In
// particular never print HTML or arbitrary structured challenge responses.
func callbackHTTPError(resp *http.Response) string {
	status := http.StatusText(resp.StatusCode)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(raw) > 4096 {
		return status
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil {
		for _, k := range []string{"message", "detail", "error"} {
			var value string
			if json.Unmarshal(fields[k], &value) == nil && value != "" {
				return status + ": " + value
			}
		}
		var nested struct{ Message string }
		if json.Unmarshal(fields["error"], &nested) == nil && nested.Message != "" {
			return status + ": " + nested.Message
		}
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media == "text/plain" && len(strings.TrimSpace(string(raw))) > 0 {
		return status + ": " + string(raw)
	}
	return status
}

func (e workoutEvents) post(ctx context.Context, sub workoutSubscription, id string, body []byte, verify bool) (int, string, string, string) {
	if !e.allowedCallback(sub.URL) {
		return 403, "", "callback_not_allowed", "callback destination rejected by URL policy"
	}
	req, err := http.NewRequestWithContext(ctx, "POST", sub.URL, bytes.NewReader(body))
	if err != nil {
		return 403, "", "request_error", redactCallbackDetail(err.Error(), sub, id, "", "")
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, sub.Secret)
	_, _ = io.WriteString(mac, id+"."+stamp+".")
	_, _ = mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", stamp)
	signature := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	req.Header.Set("webhook-signature", signature)
	var sent struct{ Challenge string }
	if verify {
		_ = json.Unmarshal(body, &sent)
	}
	sanitize := func(detail string) string {
		return redactCallbackDetail(detail, sub, id, signature, sent.Challenge)
	}
	req.Header.Set("X-MCP-Subscription-Id", sub.ID)
	resp, err := e.client.Do(req)
	if err != nil {
		// http.Client wraps transport errors in url.Error, whose Error() includes the full URL.
		var urlErr *url.Error
		detail := err.Error()
		if errors.As(err, &urlErr) {
			detail = urlErr.Err.Error()
		}
		return 0, "", workoutCallbackOutcome(err), sanitize(detail)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := http.StatusText(resp.StatusCode)
		if verify {
			detail = callbackHTTPError(resp)
		}
		return resp.StatusCode, "", "http_error", sanitize(detail)
	}
	if verify {
		var ack struct{ Challenge string }
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
		if err != nil {
			return resp.StatusCode, "", "response_read_error", sanitize(err.Error())
		}
		if len(raw) > 4096 {
			return resp.StatusCode, "", "response_too_large", "verification response exceeded 4096 bytes"
		}
		if json.Unmarshal(raw, &ack) != nil {
			return resp.StatusCode, "", "invalid_challenge_response", "response is not a JSON challenge object"
		}
		if ack.Challenge == "" {
			return resp.StatusCode, "", "invalid_challenge_response", "response challenge is missing or empty"
		}
		return resp.StatusCode, ack.Challenge, "success", ""
	}
	return resp.StatusCode, "", "success", ""
}

func (e workoutEvents) active(db *gorm.DB, now time.Time) *gorm.DB {
	active := db.Model(&workoutSubscription{}).Where("relay_workout_subscriptions.binding = ? AND expires > ?", e.binding, now)
	if e.grantCheck != nil {
		return active
	}
	return active.Where("EXISTS (SELECT 1 FROM relay_mcp_grants g WHERE g.hash = relay_workout_subscriptions.grant_hash AND g.binding = relay_workout_subscriptions.binding AND g.kind = 'active' AND g.expires_at > ?)", now)
}

func (e workoutEvents) enqueue(tx *gorm.DB, item activity) error {
	now := time.Now().UTC()
	if item.Date.Before(now.Add(-48*time.Hour)) || item.Date.After(now.Add(10*time.Minute)) {
		return nil
	}
	var subs []workoutSubscription
	if err := e.active(tx, now).Select("id", "kinds").Find(&subs).Error; err != nil {
		return err
	}
	for _, sub := range subs {
		if sub.Kinds != "" && !slices.Contains(strings.Split(sub.Kinds, ","), item.Kind) {
			continue
		}
		delivery := workoutDelivery{SubscriptionID: sub.ID, ActivityID: item.ID, EventID: "evt_" + rand.Text(), Kind: item.Kind, Occurred: now, NextAttempt: now}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&delivery).Error; err != nil {
			return err
		}
	}
	return nil
}

func (e workoutEvents) pruneSubscriptions(ctx context.Context, now time.Time) error {
	subscriptions := e.db.WithContext(ctx).Where("binding = ?", e.binding)
	if e.grantCheck != nil {
		return subscriptions.Where("expires <= ?", now).Delete(&workoutSubscription{}).Error
	}
	return subscriptions.Where("(expires <= ? OR NOT EXISTS (SELECT 1 FROM relay_mcp_grants g WHERE g.hash = relay_workout_subscriptions.grant_hash AND g.binding = relay_workout_subscriptions.binding AND g.kind = 'active' AND g.expires_at > ?))", now, now).
		Delete(&workoutSubscription{}).Error
}

func (e workoutEvents) run(ctx context.Context) {
	var pruneAfter time.Time
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if now := time.Now(); !now.Before(pruneAfter) {
			pruneAfter = now.Add(time.Hour)
			if err := e.pruneSubscriptions(ctx, now); err != nil && ctx.Err() == nil {
				pruneAfter = now.Add(time.Minute)
				e.logger.Warn("expired workout subscriptions cleanup will retry")
			}
		}
		worked, err := e.deliver(ctx)
		if err != nil && ctx.Err() == nil {
			e.logger.Warn("workout event queue will retry")
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e workoutEvents) deliver(ctx context.Context) (bool, error) {
	worked := false
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row workoutDelivery
		now := time.Now().UTC()
		err := tx.Where("next_attempt <= ?", now).
			Where("NOT EXISTS (SELECT 1 FROM relay_workout_subscriptions s WHERE s.id = relay_workout_deliveries.subscription_id AND s.binding <> ?)", e.binding).
			Order("next_attempt").Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		worked = true
		var sub workoutSubscription
		err = e.active(tx, now).Take(&sub, "id = ?", row.SubscriptionID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || now.Sub(row.Occurred) > 24*time.Hour {
			return tx.Delete(&row).Error
		}
		if err != nil {
			return err
		}
		var exists bool
		if err = tx.Raw("SELECT EXISTS (SELECT 1 FROM relay_activities WHERE id = ? AND NOT deleted)", row.ActivityID).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return tx.Delete(&row).Error
		}
		if e.grantCheck != nil {
			active, err := e.grantCheck(ctx, sub.GrantHash)
			if err != nil {
				// Preserve the queued delivery during a status outage and let
				// the worker service other subscriptions before retrying.
				return tx.Model(&row).Update("next_attempt", now.Add(time.Minute)).Error
			}
			if !active {
				return tx.Delete(&row).Error
			}
		}
		body, _ := json.Marshal(map[string]any{"eventId": row.EventID, "name": workoutCreated, "timestamp": row.Occurred, "data": map[string]string{"activity_id": row.ActivityID, "kind": row.Kind}, "cursor": nil})
		start := time.Now()
		code, _, outcome, detail := e.post(ctx, sub, row.EventID, body, false)
		e.logCallback(ctx, "delivery", code, outcome, detail, time.Since(start))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if code == 410 {
			if err = tx.Delete(&sub).Error; err != nil {
				return err
			}
		}
		retry := code == 0 || code == 408 || code == 429 || code >= 500
		if !retry || row.Attempts >= 5 {
			return tx.Delete(&row).Error
		}
		return tx.Model(&row).Updates(map[string]any{"attempts": row.Attempts + 1, "next_attempt": now.Add(time.Minute << row.Attempts)}).Error
	})
	return worked, err
}
