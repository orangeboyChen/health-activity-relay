package relay

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/orangeboyChen/health-activity-relay/internal/mcpoauth"
	"golang.org/x/oauth2"
)

const (
	publicMCPOrigin = "https://workouts.example"
	chatID          = "https://chatgpt.com/oauth/fixture-app/client.json"
	chatRedirect    = "https://chatgpt.com/connector/oauth/fixture-app"
	dexOrigin       = "https://dex.example"
	email           = "owner@example.com"
)

type oauthFixture struct {
	t                          *testing.T
	config                     mcpoauth.Config
	challenge, owner, metadata string
	verified                   bool
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	f := &oauthFixture{t: t, owner: email, verified: true, metadata: chatID}
	f.config = mcpoauth.Config{Issuer: dexOrigin, ClientID: "relay", ClientSecret: "fixture-secret", Email: email, Transport: f}
	return f
}

// Substitute only the two external HTTPS peers. Exercise the actual managed
// Relay mux, PostgreSQL grants and MCP SDK in the same process.
func (f *oauthFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	var body any
	switch r.URL.String() {
	case chatID:
		body = map[string]any{
			"client_id": f.metadata, "redirect_uris": []string{chatRedirect},
			"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": []string{"none", "private_key_jwt"},
			"response_types": []string{"code"}, "grant_types": []string{"authorization_code", "refresh_token"},
		}
	case dexOrigin + "/token":
		user, secret, ok := r.BasicAuth()
		if !ok || user != "relay" || secret != "fixture-secret" || r.FormValue("code") != "dex-code" || r.FormValue("redirect_uri") != publicMCPOrigin+"/.auth/oidc/callback" || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != f.challenge {
			f.t.Fatal("invalid Dex exchange")
		}
		body = map[string]any{"access_token": "dex-token", "token_type": "Bearer", "expires_in": 3600}
	case dexOrigin + "/userinfo":
		if r.Header.Get("Authorization") != "Bearer dex-token" {
			f.t.Fatal("missing Dex token")
		}
		body = map[string]any{"sub": "fixture", "email": f.owner, "email_verified": f.verified}
	default:
		f.t.Fatalf("unexpected upstream URL %s", r.URL)
	}
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
	return w.Result(), nil
}

func (f *oauthFixture) do(h http.Handler, r *http.Request, status int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %s: got %d want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
	}
	return w
}

func oauthRequest(method, path string) *http.Request {
	r := httptest.NewRequest(method, publicMCPOrigin+path, nil)
	if method == "POST" {
		r.Header.Set("Origin", publicMCPOrigin)
	}
	return r
}

func authParams(verifier string) url.Values {
	return url.Values{"client_id": {chatID}, "response_type": {"code"}, "redirect_uri": {chatRedirect}, "state": {"client-state"},
		"code_challenge_method": {"S256"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "resource": {publicMCPOrigin + "/mcp"}}
}

func (f *oauthFixture) authorize(h http.Handler, verifier string, status int) string {
	path := "/.idp/auth?" + authParams(verifier).Encode()
	if !strings.Contains(f.do(h, oauthRequest("GET", path), 200).Body.String(), "GPS") {
		f.t.Fatal("missing consent")
	}
	res := f.do(h, oauthRequest("POST", path), 303).Result()
	location, err := res.Location()
	if err != nil || location.Scheme+"://"+location.Host+location.Path != dexOrigin+"/auth" || location.Query().Get("code_challenge_method") != "S256" || location.Query().Get("state") == "" {
		f.t.Fatal("invalid Dex redirect")
	}
	f.challenge = location.Query().Get("code_challenge")
	cookie := res.Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		f.t.Fatal("insecure login cookie")
	}
	callback := "/.auth/oidc/callback?code=dex-code&state=" + location.Query().Get("state")
	f.do(h, oauthRequest("GET", callback), 400)
	r := oauthRequest("GET", callback)
	r.AddCookie(cookie)
	response := f.do(h, r, status)
	f.do(h, r, 400)
	if status != 302 {
		return ""
	}
	redirect, err := response.Result().Location()
	if err != nil || redirect.Scheme+"://"+redirect.Host+redirect.Path != chatRedirect || redirect.Query().Get("state") != "client-state" || redirect.Query().Get("code") == "" {
		f.t.Fatal("invalid ChatGPT callback")
	}
	return redirect.Query().Get("code")
}

func (f *oauthFixture) exchange(h http.Handler, q url.Values, status int) (string, string) {
	r := httptest.NewRequest("POST", "/.idp/token", strings.NewReader(q.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := f.do(h, r, status)
	if w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("cacheable token response")
	}
	if status != 200 {
		return "", ""
	}
	var result struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Access == "" || result.Refresh == "" {
		f.t.Fatal("missing tokens")
	}
	return result.Access, result.Refresh
}

func codeParams(code, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {chatID}, "code": {code}, "redirect_uri": {chatRedirect}, "resource": {publicMCPOrigin + "/mcp"}, "code_verifier": {verifier}}
}

func (f *oauthFixture) login(h http.Handler) string {
	verifier := oauth2.GenerateVerifier()
	access, _ := f.exchange(h, codeParams(f.authorize(h, verifier, 302), verifier), 200)
	return access
}

func TestManagedMCPOAuth(t *testing.T) {
	config, management, disabled := managedForTest(t)
	f := newOAuthFixture(t)
	f.do(disabled, oauthRequest("POST", "/mcp"), 404)
	management.MCP = f.config
	management.MCPPublicOrigin = publicMCPOrigin + "/"
	open := func() http.Handler {
		h, closeDB, err := newManaged(t.Context(), config, management, slog.New(slog.NewTextHandler(io.Discard, nil)), false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeDB)
		return h
	}
	h := open()
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		body := f.do(h, oauthRequest("GET", path), 200).Body.String()
		if !strings.Contains(body, publicMCPOrigin+"/mcp") {
			t.Fatal(body)
		}
	}
	discovery := f.do(h, oauthRequest("GET", "/.well-known/oauth-authorization-server"), 200).Body.String()
	for _, address := range []string{publicMCPOrigin + "/.idp/auth", publicMCPOrigin + "/.idp/token"} {
		if !strings.Contains(discovery, address) || strings.Contains(discovery, adminOrigin) {
			t.Fatal(discovery)
		}
	}
	if strings.Contains(discovery, "registration_endpoint") || !strings.Contains(discovery, `"client_id_metadata_document_supported":true`) {
		t.Fatal(discovery)
	}
	f.do(h, oauthRequest("POST", "/.idp/register"), 404)
	reject := func(handler http.Handler, token string) {
		for _, method := range []string{"POST", "GET", "DELETE"} {
			r := httptest.NewRequest(method, "/mcp", nil)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := f.do(handler, r, 401)
			if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Header().Get("WWW-Authenticate"), publicMCPOrigin+"/.well-known/oauth-protected-resource/mcp") {
				t.Fatal(w.Header())
			}
		}
	}
	for _, token := range []string{"", "retired-static-token", "dex-token", config.ReadToken, config.IngestToken} {
		reject(h, token)
	}
	verifier := oauth2.GenerateVerifier()
	for key, value := range map[string]string{"client_id": "https://chatgpt.com.evil.example/oauth/client.json", "redirect_uri": "https://chatgpt.com/connector/oauth/other", "code_challenge_method": "plain", "resource": adminOrigin + "/mcp", "scope": "write"} {
		q := authParams(verifier)
		q.Set(key, value)
		f.do(h, oauthRequest("POST", "/.idp/auth?"+q.Encode()), 400)
	}
	path := "/.idp/auth?" + authParams(verifier).Encode()
	r := oauthRequest("POST", path)
	r.Header.Set("Origin", adminOrigin)
	f.do(h, r, 403)
	f.metadata = "wrong"
	f.do(h, oauthRequest("POST", path), 400)
	f.metadata = chatID
	f.owner = "other@example.com"
	f.authorize(h, verifier, 403)
	f.owner = email
	f.verified = false
	f.authorize(h, verifier, 403)
	f.verified = true
	code := f.authorize(h, verifier, 302)
	for key, value := range map[string]string{"client_id": "https://chatgpt.com/oauth/client.json", "code_verifier": oauth2.GenerateVerifier(), "resource": adminOrigin + "/mcp", "redirect_uri": chatRedirect + "2", "grant_type": "password", "client_secret": "secret"} {
		params := codeParams(code, verifier)
		params.Set(key, value)
		f.exchange(h, params, 400)
	}
	params := codeParams(code, verifier)
	access, refresh := f.exchange(h, params, 200)
	f.exchange(h, params, 400)
	reject(h, refresh)
	restarted := open()
	if tools, err := trainingClient(t, restarted, access).ListTools(t.Context(), nil); err != nil || len(tools.Tools) != 3 {
		t.Fatalf("list after restart: %v", err)
	}
	db, closeDB, err := openPostgres(t.Context(), management.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	management.MCPPublicOrigin = ""
	fallback := open()
	body := f.do(fallback, oauthRequest("GET", "/.well-known/oauth-protected-resource/mcp"), 200).Body.String()
	if !strings.Contains(body, adminOrigin+"/mcp") {
		t.Fatal(body)
	}
	oldOriginRequest := oauthRequest("POST", "/mcp")
	oldOriginRequest.Header.Set("Authorization", "Bearer "+access)
	challenge := f.do(fallback, oldOriginRequest, 401).Header().Get("WWW-Authenticate")
	if !strings.Contains(challenge, adminOrigin+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatal(challenge)
	}
	management.MCPPublicOrigin = publicMCPOrigin
	management.MCP.Email = "changed@example.com"
	reject(open(), access)
	if err := db.Model(&mcpoauth.Grant{}).Where("kind = 'active'").Update("access_until", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	reject(restarted, access)
	refreshParams := url.Values{"client_id": {chatID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {publicMCPOrigin + "/mcp"}}
	next, rotated := f.exchange(restarted, refreshParams, 200)
	if next == access || rotated == refresh {
		t.Fatal("tokens not rotated")
	}
	reject(h, access)
	trainingClient(t, h, next)
	f.exchange(h, refreshParams, 400)
	reject(h, next)
	refreshParams.Set("refresh_token", rotated)
	f.exchange(h, refreshParams, 400)
}

func TestManagedMCPOverlappingLogins(t *testing.T) {
	config, management, _ := managedForTest(t)
	f := newOAuthFixture(t)
	management.MCP = f.config
	management.MCPPublicOrigin = publicMCPOrigin + "/"
	h, closeDB, err := newManaged(t.Context(), config, management, slog.Default(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	jar, _ := cookiejar.New(nil)
	origin, _ := url.Parse(publicMCPOrigin)
	type login struct{ verifier, challenge, callback string }
	var tabs [2]login
	for i := range tabs {
		verifier := oauth2.GenerateVerifier()
		req := oauthRequest("POST", "/.idp/auth?"+authParams(verifier).Encode())
		for _, cookie := range jar.Cookies(origin) {
			req.AddCookie(cookie)
		}
		res := f.do(h, req, 303).Result()
		jar.SetCookies(origin, res.Cookies())
		dex, err := res.Location()
		if err != nil {
			t.Fatal(err)
		}
		tabs[i] = login{verifier, dex.Query().Get("code_challenge"), "/.auth/oidc/callback?code=dex-code&state=" + dex.Query().Get("state")}
	}
	for _, tab := range tabs {
		f.challenge = tab.challenge
		req := oauthRequest("GET", tab.callback)
		for _, cookie := range jar.Cookies(origin) {
			req.AddCookie(cookie)
		}
		res := f.do(h, req, 302).Result()
		jar.SetCookies(origin, res.Cookies())
		redirect, err := res.Location()
		if err != nil {
			t.Fatal(err)
		}
		f.exchange(h, codeParams(redirect.Query().Get("code"), tab.verifier), 200)
	}
	if len(jar.Cookies(origin)) != 0 {
		t.Fatal("completed login left cookies behind")
	}
}

func TestMCPPublicOriginConfig(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres", "ADMIN_ORIGIN": adminOrigin, "MCP_PUBLIC_ORIGIN": publicMCPOrigin,
		"MCP_DEX_CLIENT_ID": "relay", "MCP_DEX_CLIENT_SECRET": "fixture-secret", "MCP_DEX_ISSUER": dexOrigin, "MCP_ALLOWED_EMAIL": email,
	}
	cfg, err := ManagementFromEnv(func(key string) string { return env[key] })
	if err != nil || cfg.MCPPublicOrigin != publicMCPOrigin || cfg.Origin != adminOrigin {
		t.Fatal("MCP and admin origins were not read independently")
	}
	for _, invalid := range []string{"http://workouts.example", publicMCPOrigin + "/mcp", publicMCPOrigin + "/?q=x", publicMCPOrigin + "#fragment", publicMCPOrigin + "%2f", publicMCPOrigin + "/%2f"} {
		cfg.MCPPublicOrigin = invalid
		if _, _, err := newManaged(t.Context(), testConfig(t), cfg, slog.Default(), false); err == nil || !strings.Contains(err.Error(), "MCP_PUBLIC_ORIGIN") {
			t.Fatalf("invalid origin %q: %v", invalid, err)
		}
	}
}
