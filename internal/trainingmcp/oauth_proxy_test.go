package trainingmcp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	proxyURL        = "http://proxy.example"
	chatGPTClientID = "https://chatgpt.com/oauth/fixture-app/client.json"
	chatGPTURL      = "https://chatgpt.com/connector/oauth/fixture-app"
	relayBearer     = "fixture-relay-read-token"
)

func TestOAuthProxyImage(t *testing.T) {
	image := os.Getenv("TEST_MCP_OAUTH_PROXY_IMAGE")
	if image == "" {
		t.Skip("set TEST_MCP_OAUTH_PROXY_IMAGE to exercise the deployment image")
	}

	cimdCA, tunnel := oauthMetadataFixture(t)
	var otherUser atomic.Bool
	var pkceChallenge atomic.Value
	var relayCalls atomic.Int64
	dexAndRelay := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			tunnel(w, r)
			return
		}
		dex := "http://" + r.Host
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeJSON(t, w, map[string]string{
				"authorization_endpoint": dex + "/dex/authorize",
				"token_endpoint":         dex + "/dex/token",
				"userinfo_endpoint":      dex + "/dex/userinfo",
			})
		case "/dex/authorize":
			q := r.URL.Query()
			if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != proxyURL+"/.auth/oidc/callback" {
				http.Error(w, "invalid upstream authorization request", http.StatusBadRequest)
				return
			}
			pkceChallenge.Store(q.Get("code_challenge"))
			http.Redirect(w, r, q.Get("redirect_uri")+"?"+
				url.Values{"state": {q.Get("state")}, "code": {"dex-fixture-code"}}.Encode(), http.StatusFound)
		case "/dex/token":
			if r.FormValue("code") != "dex-fixture-code" || pkceChallenge.Load() != s256(r.FormValue("code_verifier")) {
				http.Error(w, "invalid upstream code", http.StatusBadRequest)
				return
			}
			writeJSON(t, w, map[string]any{"access_token": "fixture-dex-token", "token_type": "Bearer", "expires_in": 3600})
		case "/dex/userinfo":
			if r.Header.Get("Authorization") != "Bearer fixture-dex-token" {
				http.Error(w, "invalid Dex token", http.StatusUnauthorized)
				return
			}
			subject := "owner"
			if otherUser.Load() {
				subject = "another-user"
			}
			writeJSON(t, w, map[string]string{"sub": subject})
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer "+relayBearer {
				http.Error(w, "proxy did not provide the internal credential", http.StatusUnauthorized)
				return
			}
			relayCalls.Add(1)
			writeJSON(t, w, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"tools": []map[string]string{{"name": "search_activities"}, {"name": "get_activity"}, {"name": "get_activity_series"}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	// Docker must be able to reach the fixture through the host gateway.
	dexAndRelay.Listener.Close()
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	dexAndRelay.Listener = listener
	dexAndRelay.Start()
	t.Cleanup(dexAndRelay.Close)
	dexPort := listener.Addr().(*net.TCPAddr).Port
	origin := fmt.Sprintf("http://host.docker.internal:%d", dexPort)
	proxyAddr := startOAuthProxy(t, image, origin, cimdCA)

	newClient := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		transport := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialer := new(net.Dialer)
				switch addr {
				case "proxy.example:80":
					return dialer.DialContext(ctx, network, proxyAddr)
				case fmt.Sprintf("host.docker.internal:%d", dexPort):
					return dialer.DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", dexPort))
				default:
					return nil, fmt.Errorf("unexpected external address: %s", addr)
				}
			},
		}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Jar: jar, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}

	client := newClient()
	metadata := proxyRequest(t, client, http.MethodGet, proxyURL+"/.well-known/oauth-protected-resource/mcp", nil, "", "")
	var discovery struct {
		Resource string `json:"resource"`
	}
	decodeResponse(t, metadata, http.StatusOK, &discovery)
	if discovery.Resource != proxyURL+"/mcp" {
		t.Fatalf("wrong MCP resource: %s", discovery.Resource)
	}
	authorizationMetadata := proxyRequest(t, client, http.MethodGet, proxyURL+"/.well-known/oauth-authorization-server", nil, "", "")
	var authorization struct {
		CIMDSupported        bool   `json:"client_id_metadata_document_supported"`
		RegistrationEndpoint string `json:"registration_endpoint"`
	}
	decodeResponse(t, authorizationMetadata, http.StatusOK, &authorization)
	if !authorization.CIMDSupported || authorization.RegistrationEndpoint != "" {
		t.Fatal("OAuth metadata must advertise CIMD without dynamic registration")
	}
	register := proxyRequest(t, client, http.MethodPost, proxyURL+"/.idp/register",
		strings.NewReader("{}"), "application/json", "")
	register.Body.Close()
	if register.StatusCode != http.StatusNotFound {
		t.Fatalf("dynamic client registration is still routed: %s", register.Status)
	}
	relayRequest := func(client *http.Client, token string) *http.Response {
		return proxyRequest(t, client, http.MethodPost, proxyURL+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list","id":1}`), "application/json", token)
	}
	for _, token := range []string{"", relayBearer} {
		response := relayRequest(client, token)
		if response.StatusCode != http.StatusUnauthorized || !strings.Contains(response.Header.Get("WWW-Authenticate"), "resource_metadata") {
			t.Fatalf("missing OAuth challenge: %s", response.Status)
		}
		response.Body.Close()
	}
	if relayCalls.Load() != 0 {
		t.Fatal("unauthenticated request reached the Relay")
	}

	verifier := "fixed-code-verifier-value-long-enough-for-production-format"
	query := url.Values{
		"client_id": {chatGPTClientID}, "redirect_uri": {chatGPTURL}, "response_type": {"code"},
		"state": {"test-client-state"}, "resource": {proxyURL + "/mcp"},
		"code_challenge_method": {"S256"}, "code_challenge": {s256(verifier)},
	}
	authorize := proxyURL + "/.idp/auth?" + query.Encode()

	otherUser.Store(true)
	_, rejected := followOAuth(t, newClient(), authorize)
	if !strings.Contains(rejected, "Unauthorized") && !strings.Contains(rejected, "not authorized") {
		t.Fatalf("unexpected response for disallowed user: %s", rejected)
	}
	otherUser.Store(false)
	browser := newClient()
	consentURL, consent := followOAuth(t, browser, authorize)
	if !strings.Contains(consent, "requesting authorization") {
		t.Fatalf("missing consent page: %s", consent)
	}
	response := proxyRequest(t, browser, http.MethodPost, consentURL, strings.NewReader(""), "application/x-www-form-urlencoded", "")
	redirect, err := response.Location()
	response.Body.Close()
	if err != nil || redirect.Host != "chatgpt.com" || redirect.Query().Get("state") != "test-client-state" || redirect.Query().Get("code") == "" {
		t.Fatalf("missing OAuth code: %s (%v)", response.Status, err)
	}
	tokenRequest := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {chatGPTClientID},
		"code": {redirect.Query().Get("code")}, "redirect_uri": {chatGPTURL},
		"code_verifier": {verifier}, "resource": {proxyURL + "/mcp"},
	}
	tokenResponse := proxyRequest(t, client, http.MethodPost, proxyURL+"/.idp/token",
		strings.NewReader(tokenRequest.Encode()), "application/x-www-form-urlencoded", "")
	var token struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	decodeResponse(t, tokenResponse, http.StatusOK, &token)
	var tools struct {
		Result struct {
			Tools []map[string]string `json:"tools"`
		} `json:"result"`
	}
	decodeResponse(t, relayRequest(client, token.Access), http.StatusOK, &tools)
	if len(tools.Result.Tools) != 3 || relayCalls.Load() != 1 {
		t.Fatalf("tool discovery did not reach the Relay: %+v", tools.Result)
	}

	if token.Refresh == "" {
		t.Fatal("proxy did not issue a refresh token")
	}
	refresh := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {chatGPTClientID}, "refresh_token": {token.Refresh},
		"resource": {proxyURL + "/mcp"},
	}
	renewed := proxyRequest(t, client, http.MethodPost, proxyURL+"/.idp/token",
		strings.NewReader(refresh.Encode()), "application/x-www-form-urlencoded", "")
	decodeResponse(t, renewed, http.StatusOK, &token)
	decodeResponse(t, relayRequest(client, token.Access), http.StatusOK, &tools)
	if relayCalls.Load() != 2 {
		t.Fatal("the refreshed grant could not read the Relay tools")
	}
}

func startOAuthProxy(t *testing.T, image, origin, cimdCA string) string {
	t.Helper()
	args := []string{"run", "--pull=never", "--detach", "--rm", "--publish", "127.0.0.1::8080",
		"--entrypoint", "/mcp-auth-proxy", "--read-only", "--volume", "/data",
		"--mount", "type=bind,source=" + cimdCA + ",target=/run/cimd-ca.pem,readonly"}

	if runtime.GOOS == "linux" {
		args = append(args, "--add-host", "host.docker.internal:host-gateway")
	}
	for _, value := range []string{
		"EXTERNAL_URL=" + proxyURL, "NO_AUTO_TLS=true", "LISTEN=:8080", "DATA_PATH=/data",
		"OIDC_CONFIGURATION_URL=" + origin + "/.well-known/openid-configuration",
		"OIDC_CLIENT_ID=fixture-client", "OIDC_CLIENT_SECRET=fixture-secret",
		"OIDC_ALLOWED_USERS=owner", "OIDC_USER_ID_FIELD=/sub", "OIDC_SCOPES=openid",
		"PROXY_BEARER_TOKEN=" + relayBearer, "PROXY_FORWARD_AUTHORIZATION=false",
		"HTTP_STREAMING_ONLY=true",
		"HTTPS_PROXY=" + origin, "SSL_CERT_FILE=/run/cimd-ca.pem",
	} {
		args = append(args, "--env", value)
	}
	id := strings.TrimSpace(dockerOutput(t, append(args, image, origin)...))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", "--volumes", id).Run() })
	addr := strings.TrimSpace(dockerOutput(t, "port", id, "8080/tcp"))
	client := &http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		response, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return addr
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("OAuth proxy did not start:", dockerOutput(t, "logs", id))
	return ""
}

func dockerOutput(t *testing.T, args ...string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("Docker %s failed: %v\n%s", args[0], err, output)
	}
	return string(output)
}

func followOAuth(t *testing.T, client *http.Client, next string) (string, string) {
	t.Helper()
	for range 12 {
		response := proxyRequest(t, client, http.MethodGet, next, nil, "", "")
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode < 300 || response.StatusCode >= 400 {
			return next, string(body)
		}
		location, err := response.Location()
		if err != nil {
			t.Fatal(err)
		}
		next = location.String()
	}
	t.Fatal("too many OAuth redirects")
	return "", ""
}

func proxyRequest(t *testing.T, client *http.Client, method, target string, body io.Reader, contentType, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func decodeResponse(t *testing.T, response *http.Response, status int, target any) {
	t.Helper()
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status {
		t.Fatalf("unexpected response %s: %v\n%s", response.Status, err, body)
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(target); err != nil {
		t.Fatal(err)
	}
}

func s256(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Error(err)
	}
}
