package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"golang.org/x/net/publicsuffix"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type adminUser struct{ keys []webauthn.Credential }

func (adminUser) WebAuthnID() []byte                           { return []byte("health-activity-relay-admin") }
func (adminUser) WebAuthnName() string                         { return "admin" }
func (adminUser) WebAuthnDisplayName() string                  { return "Activity administrator" }
func (u adminUser) WebAuthnCredentials() []webauthn.Credential { return u.keys }

type challenge struct {
	session       *webauthn.SessionData
	register      bool
	authenticated bool
	until         time.Time
}

type passkeys struct {
	db        *gorm.DB
	engine    *webauthn.WebAuthn
	bootstrap string
	openSetup bool
	mu        sync.Mutex
	flows     map[string]challenge
	sessions  map[string]time.Time
}

const (
	flowCookie    = "__Host-relay-flow"
	sessionCookie = "__Host-relay-session"
)

func newPasskeys(db *gorm.DB, c ManagementConfig) (*passkeys, error) {
	u, err := parseServiceURL(c.Origin)
	if err != nil || (u.Scheme != "https" && !strings.EqualFold(u.Hostname(), "localhost")) {
		return nil, errors.New("ADMIN_ORIGIN must use HTTPS or http://localhost for local access")
	}
	if c.BootstrapToken != "" && (!validToken(c.BootstrapToken) || len(c.BootstrapToken) < 32) {
		return nil, errors.New("ADMIN_BOOTSTRAP_TOKEN must be at least 32 characters without whitespace")
	}
	host := strings.ToLower(u.Hostname())
	rpID := strings.ToLower(strings.TrimSpace(c.RPID))
	if rpID == "" {
		rpID = host
	}
	if rpID != host {
		suffix, _ := publicsuffix.PublicSuffix(rpID)
		if !strings.HasSuffix(host, "."+rpID) || suffix == rpID {
			return nil, errors.New("WEBAUTHN_RP_ID must be the admin hostname or one of its registrable parent domains")
		}
	}
	name := strings.TrimSpace(c.RPDisplayName)
	if name == "" {
		name = "Health Activity Relay"
	}
	engine, err := webauthn.New(&webauthn.Config{
		RPID: rpID, RPDisplayName: name, RPOrigins: []string{u.Scheme + "://" + u.Host},
		AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired},
	})
	return &passkeys{db: db, engine: engine, bootstrap: c.BootstrapToken, openSetup: c.OpenSetup, flows: make(map[string]challenge), sessions: make(map[string]time.Time)}, err
}

func (p *passkeys) user(ctx context.Context) (adminUser, error) {
	var rows []relayPasskeyRow
	if err := p.db.WithContext(ctx).Select("credential").Order(clause.OrderByColumn{Column: clause.Column{Name: "id"}}).
		Find(&rows).Error; err != nil {
		return adminUser{}, err
	}
	u := adminUser{keys: make([]webauthn.Credential, len(rows))}
	for i, row := range rows {
		if err := json.Unmarshal(row.Credential, &u.keys[i]); err != nil {
			return adminUser{}, err
		}
	}
	return u, nil
}

func passkeyEnrolled(db *gorm.DB) (bool, error) {
	err := db.Select("id").Take(&relayPasskeyRow{}).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}
func cookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}
func (p *passkeys) signedIn(r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.sessions[cookieValue(r, sessionCookie)])
}
func (p *passkeys) end(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	delete(p.sessions, cookieValue(r, sessionCookie))
	p.mu.Unlock()
	cookie(w, sessionCookie, "", -1)
	w.WriteHeader(http.StatusNoContent)
}
func (p *passkeys) startSession(w http.ResponseWriter, r *http.Request) {
	id := rand.Text()
	now := time.Now()
	p.mu.Lock()
	for key, until := range p.sessions {
		if !now.Before(until) {
			delete(p.sessions, key)
		}
	}
	delete(p.sessions, cookieValue(r, sessionCookie))
	p.sessions[id] = now.Add(12 * time.Hour)
	p.mu.Unlock()
	cookie(w, sessionCookie, id, 12*3600)
	w.WriteHeader(http.StatusNoContent)
}

func (p *passkeys) begin(register bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, err := p.user(r.Context())
		if err != nil {
			http.Error(w, "could not read passkeys", 503)
			return
		}
		authenticated := p.signedIn(r)
		var options any
		var flow *webauthn.SessionData
		if register {
			supplied := sha256.Sum256([]byte(r.Header.Get("X-Bootstrap-Token")))
			expected := sha256.Sum256([]byte(p.bootstrap))
			canBootstrap := p.bootstrap != "" && subtle.ConstantTimeCompare(supplied[:], expected[:]) == 1
			if !authenticated && (len(user.keys) > 0 || (!p.openSetup && !canBootstrap)) {
				http.Error(w, "passkey registration requires an administrator", 401)
				return
			}
			excluded := make([]protocol.CredentialDescriptor, 0, len(user.keys))
			for _, key := range user.keys {
				excluded = append(excluded, key.Descriptor())
			}
			options, flow, err = p.engine.BeginRegistration(user, webauthn.WithExclusions(excluded))
		} else {
			options, flow, err = p.engine.BeginLogin(user)
		}
		if err != nil {
			http.Error(w, "could not start passkey verification", 400)
			return
		}
		now, id := time.Now(), rand.Text()
		p.mu.Lock()
		for key, old := range p.flows {
			if !now.Before(old.until) {
				delete(p.flows, key)
			}
		}
		delete(p.flows, cookieValue(r, flowCookie))
		if len(p.flows) >= 256 {
			p.mu.Unlock()
			http.Error(w, "too many pending sign-ins", 429)
			return
		}
		p.flows[id] = challenge{session: flow, register: register, authenticated: authenticated, until: now.Add(5 * time.Minute)}
		p.mu.Unlock()
		cookie(w, flowCookie, id, 300)
		writeJSON(w, options)
	}
}

func (p *passkeys) finish(register bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := cookieValue(r, flowCookie)
		p.mu.Lock()
		flow, ok := p.flows[id]
		delete(p.flows, id)
		p.mu.Unlock()
		cookie(w, flowCookie, "", -1)
		if !ok || flow.register != register || !time.Now().Before(flow.until) ||
			(flow.authenticated && register && !p.signedIn(r)) {
			http.Error(w, "start passkey verification again", 400)
			return
		}
		user, err := p.user(r.Context())
		if err != nil {
			http.Error(w, "could not read passkeys", 503)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		var key *webauthn.Credential
		if register {
			key, err = p.engine.FinishRegistration(user, *flow.session, r)
		} else {
			key, err = p.engine.FinishLogin(user, *flow.session, r)
		}
		if err != nil || key.Authenticator.CloneWarning {
			http.Error(w, "passkey verification failed", 401)
			return
		}
		if err := p.save(r.Context(), key, register, flow.authenticated); err != nil {
			http.Error(w, "could not save passkey verification", 409)
			return
		}
		p.startSession(w, r)
	}
}

func (p *passkeys) save(ctx context.Context, key *webauthn.Credential, register, authenticated bool) error {
	data, err := json.Marshal(key)
	if err != nil {
		return err
	}
	db := p.db.WithContext(ctx)
	row := relayPasskeyRow{ID: key.ID, Credential: data}
	if !register {
		return db.Model(&row).Update("credential", row.Credential).Error
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := lockRelayState(tx); err != nil {
			return err
		}
		if !authenticated {
			enrolled, err := passkeyEnrolled(tx)
			if err != nil {
				return err
			}
			if enrolled {
				return errors.New("administrator already enrolled")
			}
		}
		return tx.Create(&row).Error
	})
}
