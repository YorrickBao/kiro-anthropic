package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// AWS IAM Identity Center (IdC) sign-in via the OAuth 2.0 authorization code
// grant with PKCE, driven from the loopback-only admin page.
//
// Flow (all upstream calls go to https://oidc.<region>.amazonaws.com and are
// routed through the proxy-aware HTTP client):
//
//  1. /api/login/start  -> RegisterClient (public client, authorization_code +
//     refresh_token grants). We mint a PKCE verifier/challenge and a state, then
//     return an authorize URL for the user to open in their browser.
//  2. user approves in the browser; AWS redirects back to /oauth/callback on
//     this same admin origin with ?code&state.
//  3. /oauth/callback   -> CreateToken (authorization_code) exchanges the code
//     for tokens, resolves the profileArn, and persists a StoredAccount.
//
// The redirect_uri is derived from the admin request's own Host, which the
// adminHostOnly middleware guarantees is a loopback name. AWS reliably accepts
// loopback redirect URIs (RFC 8252); remote deployments reach the loopback
// admin port through an SSH tunnel, so the browser's localhost and the server's
// loopback are the same endpoint.
// ---------------------------------------------------------------------------

// kiroOIDCScopes are the CodeWhisperer scopes kiro-cli registers its client with.
var kiroOIDCScopes = []string{
	"codewhisperer:completions",
	"codewhisperer:analysis",
	"codewhisperer:conversations",
}

// kiroOIDCClientName is the clientName kiro-cli registers its OIDC clients under.
const kiroOIDCClientName = "Kiro CLI"

// loginTTL is how long a started login may stay pending before it is discarded.
const loginTTL = 10 * time.Minute

// pendingLogin holds the transient state between /api/login/start and the
// browser redirect to /oauth/callback.
type pendingLogin struct {
	clientID     string
	clientSecret string
	clientSecExp int64
	codeVerifier string
	region       string
	startURL     string
	redirectURI  string
	label        string
	provider     string
	createdAt    time.Time
}

// loginManager tracks pending logins keyed by state and performs the OIDC calls.
type loginManager struct {
	client *http.Client

	mu      sync.Mutex
	pending map[string]*pendingLogin
}

func newLoginManager(client *http.Client) *loginManager {
	return &loginManager{client: client, pending: map[string]*pendingLogin{}}
}

// oidcBase returns the SSO-OIDC endpoint base for a region.
func oidcBase(region string) string {
	if region == "" {
		region = "us-east-1"
	}
	return fmt.Sprintf("https://oidc.%s.amazonaws.com", region)
}

// gc drops pending logins older than loginTTL. Caller holds m.mu.
func (m *loginManager) gcLocked() {
	cutoff := time.Now().Add(-loginTTL)
	for k, v := range m.pending {
		if v.createdAt.Before(cutoff) {
			delete(m.pending, k)
		}
	}
}

// --- wire types --------------------------------------------------------------

type registerClientResp struct {
	ClientID              string `json:"clientId"`
	ClientSecret          string `json:"clientSecret"`
	ClientSecretExpiresAt int64  `json:"clientSecretExpiresAt"`
	AuthorizationEndpoint string `json:"authorizationEndpoint"`
	TokenEndpoint         string `json:"tokenEndpoint"`
}

type createTokenResp struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	TokenType    string `json:"tokenType"`
}

// oidcAttempts is how many tries one SSO-OIDC call gets, matching the SDK
// kiro-cli uses.
const oidcAttempts = 3

// registerClientRequest is the body of a RegisterClient call.
type registerClientRequest struct {
	ClientName   string   `json:"clientName"`
	ClientType   string   `json:"clientType"`
	Scopes       []string `json:"scopes"`
	GrantTypes   []string `json:"grantTypes,omitempty"`
	RedirectURIs []string `json:"redirectUris,omitempty"`
	IssuerURL    string   `json:"issuerUrl,omitempty"`
}

// createTokenRequest is the body of a CreateToken call.
type createTokenRequest struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	GrantType    string `json:"grantType"`
	RefreshToken string `json:"refreshToken,omitempty"`
	Code         string `json:"code,omitempty"`
	RedirectURI  string `json:"redirectUri,omitempty"`
	CodeVerifier string `json:"codeVerifier,omitempty"`
}

// oidcHTTPError is a non-2xx SSO-OIDC response.
type oidcHTTPError struct {
	url    string
	code   int
	status string
	body   string
}

func (e *oidcHTTPError) Error() string {
	return fmt.Sprintf("%s returned %s: %s", e.url, e.status, e.body)
}

// postOIDC posts a JSON body to an SSO-OIDC endpoint and decodes the JSON
// response into out. A non-2xx status is returned as an *oidcHTTPError carrying
// the (truncated) body. Transport failures and 5xx responses are retried, up to
// oidcAttempts tries in all, as the SDK kiro-cli uses does.
func postOIDC(ctx context.Context, client *http.Client, endpoint string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		err := postOIDCOnce(ctx, client, endpoint, payload, attempt, out)
		if err == nil {
			return nil
		}
		var statusErr *oidcHTTPError
		switch {
		case errors.As(err, &statusErr) && statusErr.code < 500:
			return err
		case attempt >= oidcAttempts || ctx.Err() != nil:
			return err
		}
		timer := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return err
		}
	}
}

// postOIDCOnce performs one SSO-OIDC attempt with the identity of kiro-cli's
// Rust half (the AWS SDK for Rust).
func postOIDCOnce(ctx context.Context, client *http.Client, endpoint string, payload []byte, attempt int, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	applyKiroOIDCHeaders(req)
	req.Header["amz-sdk-request"] = []string{fmt.Sprintf("attempt=%d; max=%d", attempt, oidcAttempts)}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &oidcHTTPError{url: endpoint, code: resp.StatusCode, status: resp.Status, body: readSnippet(resp.Body)}
	}
	if out == nil {
		return nil
	}
	// The request offered gzip by name, so the transport leaves the body
	// compressed and decoding is up to here.
	body := io.Reader(io.LimitReader(resp.Body, 1<<20))
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(body)
		if err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		defer gz.Close()
		body = gz
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// startLogin registers a client and returns the authorize URL and state.
func (m *loginManager) startLogin(ctx context.Context, startURL, region, label, redirectURI string) (authorizeURL, state string, err error) {
	region = strings.TrimSpace(region)
	if region == "" {
		region = "us-east-1"
	}
	startURL = strings.TrimSpace(startURL)
	if startURL == "" {
		return "", "", fmt.Errorf("start_url is required for IdC sign-in")
	}
	if !strings.HasPrefix(startURL, "https://") {
		return "", "", fmt.Errorf("start_url must begin with https://")
	}

	base := oidcBase(region)
	var reg registerClientResp
	err = postOIDC(ctx, m.client, base+"/client/register", registerClientRequest{
		ClientName:   kiroOIDCClientName,
		ClientType:   "public",
		Scopes:       kiroOIDCScopes,
		GrantTypes:   []string{"authorization_code", "refresh_token"},
		RedirectURIs: []string{redirectURI},
		IssuerURL:    startURL,
	}, &reg)
	if err != nil {
		return "", "", fmt.Errorf("register client: %w", err)
	}
	if reg.ClientID == "" {
		return "", "", fmt.Errorf("register client: empty clientId in response")
	}

	// PKCE: verifier is a high-entropy random string; challenge is its SHA-256,
	// base64url without padding (S256).
	verifier, err := randomURLSafe(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state = uuid.NewString()

	m.mu.Lock()
	m.gcLocked()
	m.pending[state] = &pendingLogin{
		clientID:     reg.ClientID,
		clientSecret: reg.ClientSecret,
		clientSecExp: reg.ClientSecretExpiresAt,
		codeVerifier: verifier,
		region:       region,
		startURL:     startURL,
		redirectURI:  redirectURI,
		label:        strings.TrimSpace(label),
		provider:     "Enterprise",
		createdAt:    time.Now(),
	}
	m.mu.Unlock()

	// Build the authorize URL. Prefer the endpoint the service advertised;
	// fall back to the conventional /authorize path.
	authEndpoint := reg.AuthorizationEndpoint
	if authEndpoint == "" {
		authEndpoint = base + "/authorize"
	}
	u, err := url.Parse(authEndpoint)
	if err != nil {
		return "", "", fmt.Errorf("parse authorization endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", reg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	// AWS SSO-OIDC's authorize endpoint expects the "scopes" (plural) parameter
	// as a comma-separated list, matching Kiro's own client behaviour.
	q.Set("scopes", strings.Join(kiroOIDCScopes, ","))
	u.RawQuery = q.Encode()
	return u.String(), state, nil
}

// completeLogin exchanges the authorization code for tokens and returns a
// StoredAccount ready to persist. It consumes the pending login for state.
func (m *loginManager) completeLogin(ctx context.Context, state, code string) (*StoredAccount, error) {
	m.mu.Lock()
	m.gcLocked()
	p := m.pending[state]
	if p != nil {
		delete(m.pending, state)
	}
	m.mu.Unlock()

	if p == nil {
		return nil, fmt.Errorf("unknown or expired login state")
	}
	if code == "" {
		return nil, fmt.Errorf("missing authorization code")
	}

	base := oidcBase(p.region)
	var tok createTokenResp
	err := postOIDC(ctx, m.client, base+"/token", createTokenRequest{
		ClientID:     p.clientID,
		ClientSecret: p.clientSecret,
		GrantType:    "authorization_code",
		Code:         code,
		RedirectURI:  p.redirectURI,
		CodeVerifier: p.codeVerifier,
	}, &tok)
	if err != nil {
		return nil, fmt.Errorf("exchange code for token: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("token endpoint returned an empty accessToken")
	}

	now := time.Now().UTC()
	acct := &StoredAccount{
		ID:                    uuid.NewString(),
		Label:                 p.label,
		Provider:              p.provider,
		AuthMethod:            "IdC",
		Region:                p.region,
		StartURL:              p.startURL,
		ClientID:              p.clientID,
		ClientSecret:          p.clientSecret,
		ClientSecretExpiresAt: p.clientSecExp,
		AccessToken:           tok.AccessToken,
		RefreshToken:          tok.RefreshToken,
		CreatedAt:             now.Format(time.RFC3339),
	}
	if tok.ExpiresIn > 0 {
		acct.ExpiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second).Format("2006-01-02T15:04:05.000Z")
	}

	// Resolve the profileArn best-effort; failure is non-fatal (it can be
	// resolved later when the account is put into service).
	if arn, err := resolveProfileArn(ctx, m.client, p.region, tok.AccessToken); err == nil {
		acct.ProfileArn = arn
	}
	ident := fetchAccountIdentity(ctx, m.client, p.region, acct.ProfileArn, tok.AccessToken)
	acct.Email = ident.Email
	acct.UserID = ident.UserID
	// profileArn/email/userId are best-effort here. If none could be resolved the
	// account is still usable: profileArn() in selector.go lazily resolves it at
	// request time using a refreshed token, and persists it back to the store.
	return acct, nil
}

// refreshAccountToken performs an SSO-OIDC refresh_token grant for a stored IdC
// account, using the account's own clientId/clientSecret/refreshToken. It
// returns the new access token, refresh token (may be unchanged) and RFC3339
// expiry. It operates on a StoredAccount and does not touch Kiro's on-disk cache.
func refreshAccountToken(ctx context.Context, client *http.Client, a StoredAccount) (accessToken, refreshToken, expiresAt string, err error) {
	if a.RefreshToken == "" {
		return "", "", "", fmt.Errorf("account has no refreshToken")
	}
	if a.ClientID == "" || a.ClientSecret == "" {
		return "", "", "", fmt.Errorf("account has no client registration")
	}
	region := a.Region
	if region == "" {
		region = "us-east-1"
	}

	// CreateToken is an unauthenticated public API; the account's own client
	// registration is the credential.
	var tok createTokenResp
	err = postOIDC(ctx, client, oidcBase(region)+"/token", createTokenRequest{
		ClientID:     a.ClientID,
		ClientSecret: a.ClientSecret,
		GrantType:    "refresh_token",
		RefreshToken: a.RefreshToken,
	}, &tok)
	if err != nil {
		return "", "", "", fmt.Errorf("call SSO-OIDC CreateToken: %w", err)
	}
	if tok.AccessToken == "" {
		return "", "", "", fmt.Errorf("CreateToken returned an empty accessToken")
	}
	accessToken = tok.AccessToken
	refreshToken = tok.RefreshToken
	if tok.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).
			UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return accessToken, refreshToken, expiresAt, nil
}

// randomURLSafe returns n random bytes encoded as base64url without padding.
func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// accountIdentity is the stable identity resolved from getUsageLimits: the
// account email and the IAM Identity Center userId. Both come from the same
// response, so either both are populated or both are empty.
type accountIdentity struct {
	Email  string
	UserID string
}

// fetchAccountIdentity resolves the account email and IdC userId from the
// userInfo of a GetUsageLimits call made with the given bearer token. It is
// best-effort: a zero accountIdentity is returned on any failure. Email is
// cosmetic (shown in the admin list); userId is the primary dedup key (see
// StoredAccount.UserID).
func fetchAccountIdentity(ctx context.Context, client *http.Client, region, arn, accessToken string) accountIdentity {
	raw, err := NewKiroClient(client).usageRaw(ctx, region, accessToken, arn)
	if err != nil {
		return accountIdentity{}
	}
	u, err := parseKiroUsage(raw)
	if err != nil {
		return accountIdentity{}
	}
	return accountIdentity{Email: u.Email, UserID: u.UserID}
}

// resolveProfileArn returns the first profile arn the account may use
// (AmazonCodeWhispererService.ListAvailableProfiles).
func resolveProfileArn(ctx context.Context, client *http.Client, region, accessToken string) (string, error) {
	return NewKiroClient(client).ResolveProfileArn(ctx, region, accessToken)
}
