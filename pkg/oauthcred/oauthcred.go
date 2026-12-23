// Package oauthcred holds the rotating Slack user OAuth credential: its record,
// its Keychain store and lock, the refresh that rotates it, and the PKCE login
// that creates it.
package oauthcred

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/slack-go/slack"
)

const RecordVersion = 1

// The environment variables naming the managed OAuth login, read by the
// server and by slack-mcp-auth.
const (
	EnvKeychainAccount = "SLACK_MCP_OAUTH_KEYCHAIN_ACCOUNT"
	EnvClientID        = "SLACK_MCP_OAUTH_CLIENT_ID"
	EnvClientSecret    = "SLACK_MCP_OAUTH_CLIENT_SECRET"
	// The workspace and user slack-mcp-auth login must sign in as. Only that
	// command reads them.
	EnvTeamID = "SLACK_MCP_OAUTH_TEAM_ID"
	EnvUserID = "SLACK_MCP_OAUTH_USER_ID"
)

var ErrRefreshUnavailable = errors.New("OAuth refresh is unavailable")

// Record holds live tokens: never log it or return it to a client.
type Record struct {
	Version           int       `json:"version"`
	AccessToken       string    `json:"access_token"`
	RefreshToken      string    `json:"refresh_token,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitempty"`
	Generation        uint64    `json:"generation"`
	TeamID            string    `json:"team_id,omitempty"`
	UserID            string    `json:"user_id,omitempty"`
	Scopes            []string  `json:"scopes,omitempty"`
	PendingValidation bool      `json:"pending_validation,omitempty"`
	RequiredScopes    []string  `json:"required_scopes,omitempty"`
}

func (Record) String() string { return "[REDACTED OAuth credential]" }

func (r Record) validate() error {
	if r.Version != RecordVersion {
		return fmt.Errorf("unsupported OAuth credential version %d", r.Version)
	}
	if strings.TrimSpace(r.AccessToken) == "" {
		return errors.New("OAuth credential has no access token")
	}
	return nil
}

func (r Record) expiring(now time.Time) bool {
	return !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now.Add(earlyRefresh))
}

type Store interface {
	Load(context.Context) (Record, error)
	SaveIfGeneration(context.Context, uint64, Record) error
}

var ErrGenerationChanged = errors.New("OAuth credential generation changed")

type RefreshResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	Scopes       []string
}

// complete reports whether the grant can rotate again.
func (r RefreshResult) complete() bool {
	return r.AccessToken != "" && r.RefreshToken != "" && !r.ExpiresAt.IsZero()
}

// grantFrom reads the user grant of an oauth.v2.access answer, falling back to
// the top-level token. ExpiresAt counts from issued and stays zero when Slack
// sent no lifetime.
func grantFrom(response slack.OAuthV2Response, issued time.Time) RefreshResult {
	accessToken, refreshToken := response.AuthedUser.AccessToken, response.AuthedUser.RefreshToken
	expiresIn, scope := response.AuthedUser.ExpiresIn, response.AuthedUser.Scope
	if accessToken == "" {
		accessToken, refreshToken = response.AccessToken, response.RefreshToken
		expiresIn, scope = response.ExpiresIn, response.Scope
	}
	grant := RefreshResult{AccessToken: accessToken, RefreshToken: refreshToken, Scopes: splitScopes(scope)}
	if expiresIn > 0 {
		grant.ExpiresAt = issued.Add(time.Duration(expiresIn) * time.Second).UTC()
	}
	return grant
}

type Refresher interface {
	Refresh(context.Context, string) (RefreshResult, error)
}

// SlackRefresher rotates the credential through oauth.v2.access. HTTPClient
// is required; build it with transport.ProvideHTTPClient so the call honors
// the proxy, CA and GovSlack settings.
type SlackRefresher struct {
	HTTPClient   *http.Client
	ClientID     string
	ClientSecret string
}

func (r *SlackRefresher) Refresh(ctx context.Context, refreshToken string) (RefreshResult, error) {
	if r.ClientID == "" {
		return RefreshResult{}, ErrRefreshUnavailable
	}
	form := url.Values{
		"client_id":     {r.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if r.ClientSecret != "" {
		form.Set("client_secret", r.ClientSecret)
	}
	response, err := oauthAccess(ctx, r.HTTPClient, form)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("refresh Slack OAuth token: %w", err)
	}
	grant := grantFrom(response, time.Now())
	if !grant.complete() {
		return RefreshResult{}, errors.New("refresh Slack OAuth token: incomplete rotated credential")
	}
	return grant, nil
}

func splitScopes(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
}

type Manager struct {
	store     Store
	refresher Refresher
	lock      func(context.Context, func() error) error
	validate  func(context.Context, Record) error
	pending   *Record
	mu        sync.Mutex
}

func (m *Manager) WithValidator(validate func(context.Context, Record) error) *Manager {
	m.validate = validate
	return m
}

// earlyRefresh is how long before expiry Current rotates the credential.
const earlyRefresh = 5 * time.Minute

// oauthRotateTimeout bounds one refresh call plus the save of the token it
// returns. It is independent of the caller's context; see Current.
const oauthRotateTimeout = 30 * time.Second

// NewManager builds a Manager. lock serializes refreshes across processes;
// production passes WithLock.
func NewManager(store Store, refresher Refresher, lock func(context.Context, func() error) error) *Manager {
	return &Manager{
		store: store, refresher: refresher, lock: lock,
	}
}

// Current serializes refresh in-process and across processes. It reloads after
// taking the lock so a waiter observes the winner's rotated refresh token.
func (m *Manager) Current(ctx context.Context) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var current Record
	err := m.lock(ctx, func() error {
		record, err := m.store.Load(ctx)
		if err != nil {
			return err
		}
		if err := record.validate(); err != nil {
			return err
		}
		if m.pending != nil {
			pending := *m.pending
			pending.Scopes = append([]string(nil), m.pending.Scopes...)
			pending.RequiredScopes = append([]string(nil), m.pending.RequiredScopes...)
			if err := m.store.SaveIfGeneration(ctx, pending.Generation-1, pending); err != nil {
				if errors.Is(err, ErrGenerationChanged) {
					m.pending = nil
				}
				return fmt.Errorf("persist pending rotated OAuth credential: %w", err)
			}
			m.pending = nil
			record = pending
		}
		if record.PendingValidation {
			if record, err = m.commitValidated(ctx, record); err != nil {
				return err
			}
		}
		if !record.expiring(time.Now()) {
			current = record
			return nil
		}
		if m.refresher == nil || record.RefreshToken == "" {
			return ErrRefreshUnavailable
		}
		// Slack may consume the old refresh token as soon as it is sent, so
		// the call and the save of its replacement run to completion even if
		// ctx ends: a shutdown or the caller's deadline must not leave the
		// only valid refresh token in memory.
		rotateCtx, cancelRotate := context.WithTimeout(context.WithoutCancel(ctx), oauthRotateTimeout)
		defer cancelRotate()
		rotated, err := m.refresher.Refresh(rotateCtx, record.RefreshToken)
		if err != nil {
			return fmt.Errorf("refresh OAuth credential: %w", err)
		}
		if !rotated.complete() {
			return errors.New("refresh OAuth credential: incomplete rotated credential")
		}
		requiredScopes := append([]string(nil), record.Scopes...)
		record.AccessToken = rotated.AccessToken
		record.RefreshToken = rotated.RefreshToken
		record.ExpiresAt = rotated.ExpiresAt.UTC()
		record.Scopes = append([]string(nil), rotated.Scopes...)
		record.Generation++
		record.PendingValidation = true
		record.RequiredScopes = requiredScopes
		pending := record
		pending.Scopes = append([]string(nil), record.Scopes...)
		pending.RequiredScopes = append([]string(nil), record.RequiredScopes...)
		m.pending = &pending
		// Slack refresh tokens rotate on use. Persist the replacement before
		// checks that may fail so the consumed token is never left durable.
		if err := m.store.SaveIfGeneration(rotateCtx, record.Generation-1, record); err != nil {
			return fmt.Errorf("persist rotated OAuth credential: %w", err)
		}
		m.pending = nil
		current, err = m.commitValidated(ctx, record)
		return err
	})
	return current, err
}

func (m *Manager) commitValidated(ctx context.Context, record Record) (Record, error) {
	if missing := MissingScopes(record.RequiredScopes, record.Scopes); len(missing) != 0 {
		return Record{}, fmt.Errorf("validate rotated OAuth credential: lost required scopes: %s", strings.Join(missing, ","))
	}
	if m.validate != nil {
		if err := m.validate(ctx, record); err != nil {
			return Record{}, fmt.Errorf("validate rotated OAuth credential: %w", err)
		}
	}
	record.PendingValidation = false
	record.RequiredScopes = nil
	if err := m.store.SaveIfGeneration(ctx, record.Generation, record); err != nil {
		return Record{}, fmt.Errorf("commit validated OAuth credential: %w", err)
	}
	return record, nil
}

// MissingScopes preserves the order of the required scopes.
func MissingScopes(required, actual []string) []string {
	have := make(map[string]struct{}, len(actual))
	for _, scope := range actual {
		have[scope] = struct{}{}
	}
	var missing []string
	for _, scope := range required {
		if _, ok := have[scope]; !ok {
			missing = append(missing, scope)
		}
	}
	return missing
}

const LoginTimeout = 10 * time.Minute

type PKCE struct {
	State       string
	Verifier    string
	Challenge   string
	RedirectURI string
	ExpiresAt   time.Time
	used        bool
	mu          sync.Mutex
}

func NewPKCE(redirectURI string) (*PKCE, error) {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.Fragment != "" {
		return nil, errors.New("OAuth redirect must be an exact HTTP loopback URL")
	}
	state, err := randomURLToken(32)
	if err != nil {
		return nil, err
	}
	verifier, err := randomURLToken(64)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(verifier))
	return &PKCE{
		State: state, Verifier: verifier,
		Challenge:   base64.RawURLEncoding.EncodeToString(digest[:]),
		RedirectURI: u.String(),
		ExpiresAt:   time.Now().Add(LoginTimeout),
	}, nil
}

func (p *PKCE) ValidateCallback(state string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		return errors.New("OAuth callback already consumed")
	}
	if !time.Now().Before(p.ExpiresAt) {
		return errors.New("OAuth callback state expired")
	}
	if state != p.State {
		return errors.New("OAuth callback state mismatch")
	}
	p.used = true
	return nil
}

func randomURLToken(bytes int) (string, error) {
	raw := make([]byte, bytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate OAuth secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// CommitAuthorized saves a login's credential once it can rotate, holds the
// required scopes and passes validateIdentity.
func CommitAuthorized(
	ctx context.Context,
	store Store,
	expectedGeneration uint64,
	record Record,
	requiredScopes []string,
	validateIdentity func(context.Context, Record) error,
) error {
	if err := record.validate(); err != nil {
		return err
	}
	if record.RefreshToken == "" || record.ExpiresAt.IsZero() {
		return errors.New("authorized OAuth credential is not rotation-capable")
	}
	if missing := MissingScopes(requiredScopes, record.Scopes); len(missing) != 0 {
		return fmt.Errorf("authorized OAuth credential is missing required scopes: %s", strings.Join(missing, ","))
	}
	if err := validateIdentity(ctx, record); err != nil {
		return fmt.Errorf("validate authorized OAuth identity: %w", err)
	}
	return store.SaveIfGeneration(ctx, expectedGeneration, record)
}

// ExchangeCode trades the callback's authorization code for a credential.
// client is required, as for SlackRefresher.
func ExchangeCode(
	ctx context.Context,
	client *http.Client,
	clientID, clientSecret, code, callbackState string,
	authorization *PKCE,
) (Record, error) {
	if authorization == nil {
		return Record{}, errors.New("PKCE authorization state is required")
	}
	issued := time.Now()
	if err := authorization.ValidateCallback(callbackState); err != nil {
		return Record{}, err
	}
	if clientID == "" || code == "" {
		return Record{}, errors.New("OAuth client ID and authorization code are required")
	}
	form := url.Values{
		"client_id":     {clientID},
		"code":          {code},
		"redirect_uri":  {authorization.RedirectURI},
		"code_verifier": {authorization.Verifier},
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	exchanged, err := oauthAccess(ctx, client, form)
	if err != nil {
		return Record{}, fmt.Errorf("exchange Slack OAuth code: %w", err)
	}
	grant := grantFrom(exchanged, issued)
	record := Record{
		Version: RecordVersion, AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken,
		ExpiresAt: grant.ExpiresAt, TeamID: exchanged.Team.ID, UserID: exchanged.AuthedUser.ID, Scopes: grant.Scopes,
	}
	if err := record.validate(); err != nil {
		return Record{}, err
	}
	if !grant.complete() {
		return Record{}, errors.New("Slack OAuth exchange did not return rotating credentials")
	}
	return record, nil
}

func oauthAccess(ctx context.Context, client slackhttp.Doer, form url.Values) (slack.OAuthV2Response, error) {
	var response slack.OAuthV2Response
	err := slackhttp.Call(ctx, client, slackhttp.Request{URL: slackhttp.SlackAPIBase() + "oauth.v2.access", Form: form}, &response)
	return response, err
}
