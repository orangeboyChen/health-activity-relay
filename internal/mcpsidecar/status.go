package mcpsidecar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

type Status struct {
	client                            *http.Client
	endpoint, token, principal, owner string
}

func (c Config) Status(env func(string) string) (Status, error) {
	raw, token := env("MCP_SIDECAR_GRANT_STATUS_URL"), env("MCP_SIDECAR_GRANT_STATUS_TOKEN")
	endpoint, err := url.Parse(raw)
	actual := sha256.Sum256([]byte(token))
	if !c.Enabled() || err != nil || endpoint.User != nil || endpoint.Hostname() == "" || endpoint.Path != "/_sidecar/grant-status" ||
		endpoint.RawPath != "" || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !net.ParseIP(endpoint.Hostname()).IsLoopback())) ||
		!validCredential(token) || subtle.ConstantTimeCompare(actual[:], c.token[:]) == 1 {
		return Status{}, errors.New("configure a private MCP_SIDECAR_GRANT_STATUS_URL and independent MCP_SIDECAR_GRANT_STATUS_TOKEN")
	}
	digest := sha256.Sum256([]byte(c.principal))
	return Status{
		client: &http.Client{
			Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext},
			Timeout:       3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint: raw, token: token, principal: c.principal, owner: "sidecar:" + hex.EncodeToString(digest[:]),
	}, nil
}

func (s Status) Owner() string { return s.owner }

var errStatus = errors.New("MCP sidecar grant status unavailable")

func (s Status) Active(ctx context.Context, id string) (bool, error) {
	if !grant.MatchString(id) {
		return false, nil
	}
	body, _ := json.Marshal(map[string]string{"grant_id": id})
	req, err := http.NewRequestWithContext(ctx, "POST", s.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, errStatus
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, errStatus
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, errStatus
	}
	var state struct {
		Active    *bool     `json:"active"`
		Principal string    `json:"principal"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &state) != nil || state.Active == nil {
		return false, errStatus
	}
	return *state.Active && state.Principal == s.principal && state.ExpiresAt.After(time.Now()), nil
}
