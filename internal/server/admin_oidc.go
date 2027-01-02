package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/rs/zerolog/log"
	"golang.org/x/oauth2"

	"github.com/m1k1o/neko-rooms/internal/config"
)

const oidcTxCookie = "neko_rooms_oidc_tx"
const oidcTxTTL = 10 * time.Minute
const oidcTxMaxEntries = 256
const oidcDiscoveryTimeout = 10 * time.Second
const oidcBackchannelTimeout = 15 * time.Second

// oidcRewriteTransport rewrites backchannel OIDC requests (discovery, token
// exchange, JWKS) targeting the public issuer origin to an optional internal
// base URL so containerized deployments avoid public hairpin while keeping
// browser authorization redirects and ID token issuer validation on the public
// issuer URL.
type oidcRewriteTransport struct {
	issuerURL   *url.URL
	internalURL *url.URL
	base        http.RoundTripper
}

func sameURLOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		originPort(a) == originPort(b)
}

func (t *oidcRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.issuerURL == nil || t.internalURL == nil || !sameURLOrigin(req.URL, t.issuerURL) {
		return base.RoundTrip(req)
	}
	issuerBase := strings.TrimRight(t.issuerURL.Path, "/")
	if issuerBase != "" && req.URL.Path != issuerBase && !strings.HasPrefix(req.URL.Path, issuerBase+"/") {
		return base.RoundTrip(req)
	}

	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = t.internalURL.Scheme
	cloned.URL.Host = t.internalURL.Host
	cloned.Host = t.internalURL.Host

	internalBase := strings.TrimRight(t.internalURL.Path, "/")
	suffix := strings.TrimPrefix(req.URL.Path, issuerBase)
	if suffix != "" && !strings.HasPrefix(suffix, "/") {
		suffix = "/" + suffix
	}
	rewrittenPath := internalBase + suffix
	if rewrittenPath == "" {
		rewrittenPath = "/"
	}
	cloned.URL.Path = rewrittenPath
	cloned.URL.RawPath = ""
	return base.RoundTrip(cloned)
}

type oidcTransaction struct {
	state       string
	nonce       string
	verifier    string
	next        string
	redirectURL string
	createdAt   time.Time
	expiresAt   time.Time
}

type oidcClaims struct {
	Subject           string   `json:"sub"`
	PreferredUsername string   `json:"preferred_username"`
	Email             string   `json:"email"`
	EmailVerified     bool     `json:"email_verified"`
	Groups            []string `json:"groups"`
}

type adminOIDC struct {
	cfg              config.AdminOIDC
	issuer           string
	clientID         string
	clientSecret     string
	redirectOverride string
	scopes           []string
	allowedSubjects  map[string]struct{}
	allowedEmails    map[string]struct{}
	allowedUsernames map[string]struct{}
	backchannel      *http.Client
	now              func() time.Time

	providerMu sync.Mutex
	provider   *oidc.Provider
	verifier   *oidc.IDTokenVerifier

	txMu sync.Mutex
	txs  map[string]oidcTransaction
}

func newAdminOIDC(cfg config.AdminOIDC, now func() time.Time) (*adminOIDC, error) {
	if now == nil {
		now = time.Now
	}
	issuer := strings.TrimSpace(cfg.Issuer)
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		return nil, fmt.Errorf("invalid admin.oidc.issuer: %w", err)
	}
	secret, err := cfg.ResolveClientSecret()
	if err != nil {
		return nil, err
	}

	var transport http.RoundTripper = http.DefaultTransport
	if internalRaw := strings.TrimSpace(cfg.InternalBaseURL); internalRaw != "" {
		internalURL, err := url.Parse(internalRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid admin.oidc.internal_base_url: %w", err)
		}
		transport = &oidcRewriteTransport{
			issuerURL:   issuerURL,
			internalURL: internalURL,
			base:        http.DefaultTransport,
		}
	}

	o := &adminOIDC{
		cfg:              cfg,
		issuer:           issuer,
		clientID:         strings.TrimSpace(cfg.ClientID),
		clientSecret:     secret,
		redirectOverride: strings.TrimSpace(cfg.RedirectURL),
		scopes:           cfg.EffectiveScopes(),
		allowedSubjects:  makeStringSet(cfg.AllowedSubjects, false),
		allowedEmails:    makeStringSet(cfg.AllowedEmails, true),
		allowedUsernames: makeStringSet(cfg.AllowedUsernames, false),
		backchannel: &http.Client{
			Transport: transport,
			Timeout:   oidcBackchannelTimeout,
		},
		now: now,
		txs: make(map[string]oidcTransaction),
	}
	return o, nil
}

func makeStringSet(items []string, lowercase bool) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if lowercase {
				trimmed = strings.ToLower(trimmed)
			}
			set[trimmed] = struct{}{}
		}
	}
	return set
}

// ensureProvider lazily initializes and caches the OIDC discovery provider and
// ID token verifier. Failed attempts are never cached so the service starts
// cleanly and recovers automatically once the IdP is reachable.
func (o *adminOIDC) ensureProvider(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	o.providerMu.Lock()
	defer o.providerMu.Unlock()

	if o.provider != nil && o.verifier != nil {
		return o.provider, o.verifier, nil
	}

	discoverCtx, cancel := context.WithTimeout(oidc.ClientContext(ctx, o.backchannel), oidcDiscoveryTimeout)
	defer cancel()

	provider, err := oidc.NewProvider(discoverCtx, o.issuer)
	if err != nil {
		return nil, nil, err
	}
	jwksCtx := oidc.ClientContext(context.Background(), o.backchannel)
	verifier := provider.VerifierContext(jwksCtx, &oidc.Config{
		ClientID: o.clientID,
		Now:      o.now,
	})
	o.provider = provider
	o.verifier = verifier
	return provider, verifier, nil
}

func (o *adminOIDC) oauth2Config(provider *oidc.Provider, redirectURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     o.clientID,
		ClientSecret: o.clientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  redirectURL,
		Scopes:       o.scopes,
	}
}

func (o *adminOIDC) resolveRedirectURL(a *adminAuth, r *http.Request) string {
	if o.redirectOverride != "" {
		return o.redirectOverride
	}
	return a.requestOrigin(r).String() + a.oidcCallbackURL()
}

func randomOIDCToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (o *adminOIDC) createTransaction(next, redirectURL string) (string, oidcTransaction, error) {
	txID, err := randomOIDCToken()
	if err != nil {
		return "", oidcTransaction{}, err
	}
	state, err := randomOIDCToken()
	if err != nil {
		return "", oidcTransaction{}, err
	}
	nonce, err := randomOIDCToken()
	if err != nil {
		return "", oidcTransaction{}, err
	}
	now := o.now().UTC()
	tx := oidcTransaction{
		state:       state,
		nonce:       nonce,
		verifier:    oauth2.GenerateVerifier(),
		next:        next,
		redirectURL: redirectURL,
		createdAt:   now,
		expiresAt:   now.Add(oidcTxTTL),
	}

	o.txMu.Lock()
	defer o.txMu.Unlock()
	for id, existing := range o.txs {
		if !now.Before(existing.expiresAt) {
			delete(o.txs, id)
		}
	}
	for len(o.txs) >= oidcTxMaxEntries {
		var oldestID string
		var oldestTime time.Time
		first := true
		for id, existing := range o.txs {
			if first || existing.createdAt.Before(oldestTime) || (existing.createdAt.Equal(oldestTime) && id < oldestID) {
				oldestID = id
				oldestTime = existing.createdAt
				first = false
			}
		}
		if oldestID == "" {
			break
		}
		delete(o.txs, oldestID)
	}
	o.txs[txID] = tx
	return txID, tx, nil
}

func (o *adminOIDC) popTransaction(txID string) (oidcTransaction, bool) {
	if txID == "" {
		return oidcTransaction{}, false
	}
	now := o.now().UTC()
	o.txMu.Lock()
	tx, ok := o.txs[txID]
	if ok {
		delete(o.txs, txID)
	}
	o.txMu.Unlock()
	if !ok || !now.Before(tx.expiresAt) {
		return oidcTransaction{}, false
	}
	return tx, true
}

func constantTimeStringEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// isAllowed enforces fail-closed authorization against configured allowlists.
// When multiple allowlists are configured, every non-empty allowlist must match.
func (o *adminOIDC) isAllowed(claims oidcClaims) bool {
	if len(o.allowedSubjects) == 0 && len(o.allowedEmails) == 0 && len(o.allowedUsernames) == 0 {
		return false
	}
	if len(o.allowedSubjects) > 0 {
		if _, ok := o.allowedSubjects[strings.TrimSpace(claims.Subject)]; !ok {
			return false
		}
	}
	if len(o.allowedUsernames) > 0 {
		if _, ok := o.allowedUsernames[strings.TrimSpace(claims.PreferredUsername)]; !ok {
			return false
		}
	}
	if len(o.allowedEmails) > 0 {
		if !claims.EmailVerified {
			return false
		}
		if _, ok := o.allowedEmails[strings.ToLower(strings.TrimSpace(claims.Email))]; !ok {
			return false
		}
	}
	return true
}

func oidcSessionUsername(claims oidcClaims) string {
	if u := strings.TrimSpace(claims.PreferredUsername); u != "" {
		return u
	}
	if e := strings.TrimSpace(claims.Email); e != "" {
		return e
	}
	return strings.TrimSpace(claims.Subject)
}

func (a *adminAuth) oidcTxCookieObj(r *http.Request, value string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     oidcTxCookie,
		Value:    value,
		Path:     a.prefix + "/auth/oidc",
		HttpOnly: true,
		Secure:   a.requestOrigin(r).Scheme == "https",
		SameSite: http.SameSiteLaxMode,
		Expires:  expires,
		MaxAge:   maxAge,
	}
}

func (a *adminAuth) clearOIDCTxCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, a.oidcTxCookieObj(r, "", time.Unix(1, 0), -1))
}

func (a *adminAuth) localFallbackURL(next string) string {
	if !a.config.Admin.OIDCLocalFallbackEnabled() {
		return ""
	}
	if next != "" && next != a.root() {
		return a.loginURL() + "?local=1&next=" + url.QueryEscape(next)
	}
	return a.loginURL() + "?local=1"
}

func (a *adminAuth) oidcLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if a.mode != "oidc" || a.oidc == nil {
		http.Redirect(w, r, a.root(), http.StatusSeeOther)
		return
	}
	next := a.safeNext(r.URL.Query().Get("next"))
	if a.sessionValid(r) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}

	provider, _, err := a.oidc.ensureProvider(r.Context())
	if err != nil {
		log.Warn().Err(err).Str("issuer", a.oidc.issuer).Msg("OIDC provider discovery failed")
		retryURL := a.oidcLoginURL()
		if next != a.root() {
			retryURL += "?next=" + url.QueryEscape(next)
		}
		a.messagePage(w, http.StatusServiceUnavailable, oidcMessageView{
			Title:          "SSO Unavailable",
			Heading:        "neko-rooms · SSO sign in",
			Error:          "Single sign-on is temporarily unavailable. Please try again shortly.",
			PrimaryLabel:   "Retry SSO sign in",
			PrimaryURL:     retryURL,
			SecondaryLabel: "Sign in with local credentials",
			SecondaryURL:   a.localFallbackURL(next),
		})
		return
	}

	redirectURL := a.oidc.resolveRedirectURL(a, r)
	txID, tx, err := a.oidc.createTransaction(next, redirectURL)
	if err != nil {
		http.Error(w, "unable to initialize SSO sign-in", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.oidcTxCookieObj(r, txID, tx.expiresAt, int(oidcTxTTL.Seconds())))

	oauth2Cfg := a.oidc.oauth2Config(provider, redirectURL)
	authURL := oauth2Cfg.AuthCodeURL(
		tx.state,
		oidc.Nonce(tx.nonce),
		oauth2.S256ChallengeOption(tx.verifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (a *adminAuth) oidcCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if a.mode != "oidc" || a.oidc == nil {
		http.NotFound(w, r)
		return
	}

	// Always clear the short-lived transaction cookie on callback, whether
	// authentication succeeds or fails.
	a.clearOIDCTxCookie(w, r)

	renderError := func(status int, errText string, next string) {
		retryURL := a.oidcLoginURL()
		if next != "" && next != a.root() {
			retryURL += "?next=" + url.QueryEscape(next)
		}
		a.messagePage(w, status, oidcMessageView{
			Title:          "Sign-in Failed",
			Heading:        "neko-rooms · SSO sign in",
			Error:          errText,
			PrimaryLabel:   "Try SSO sign in again",
			PrimaryURL:     retryURL,
			SecondaryLabel: "Sign in with local credentials",
			SecondaryURL:   a.localFallbackURL(next),
		})
	}

	txCookie, cookieErr := r.Cookie(oidcTxCookie)
	if idpErr := strings.TrimSpace(r.URL.Query().Get("error")); idpErr != "" {
		if cookieErr == nil {
			_, _ = a.oidc.popTransaction(txCookie.Value)
		}
		log.Warn().Str("error", idpErr).Msg("OIDC identity provider returned an error")
		renderError(http.StatusUnauthorized, "Identity provider rejected sign-in ("+idpErr+").", a.root())
		return
	}

	if cookieErr != nil || txCookie.Value == "" {
		renderError(http.StatusBadRequest, "Sign-in session is missing or expired. Please try again.", a.root())
		return
	}

	tx, ok := a.oidc.popTransaction(txCookie.Value)
	if !ok {
		renderError(http.StatusBadRequest, "Sign-in session is invalid, expired, or already used. Please try again.", a.root())
		return
	}

	state := r.URL.Query().Get("state")
	if !constantTimeStringEqual(state, tx.state) {
		renderError(http.StatusBadRequest, "Invalid sign-in state. Please try again.", tx.next)
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		renderError(http.StatusBadRequest, "Missing authorization code from identity provider.", tx.next)
		return
	}

	provider, verifier, err := a.oidc.ensureProvider(r.Context())
	if err != nil {
		log.Warn().Err(err).Str("issuer", a.oidc.issuer).Msg("OIDC provider discovery failed during callback")
		renderError(http.StatusServiceUnavailable, "Single sign-on is temporarily unavailable. Please try again.", tx.next)
		return
	}

	backchannelCtx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), a.oidc.backchannel), oidcBackchannelTimeout)
	defer cancel()

	oauth2Cfg := a.oidc.oauth2Config(provider, tx.redirectURL)
	token, err := oauth2Cfg.Exchange(backchannelCtx, code, oauth2.VerifierOption(tx.verifier))
	if err != nil {
		log.Warn().Err(err).Msg("OIDC token exchange failed")
		renderError(http.StatusBadGateway, "Unable to complete SSO token exchange.", tx.next)
		return
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		log.Warn().Msg("OIDC token response missing id_token")
		renderError(http.StatusBadGateway, "Identity provider did not return an ID token.", tx.next)
		return
	}

	idToken, err := verifier.Verify(backchannelCtx, rawIDToken)
	if err != nil {
		log.Warn().Err(err).Msg("OIDC ID token verification failed")
		renderError(http.StatusUnauthorized, "Identity token verification failed.", tx.next)
		return
	}

	if !constantTimeStringEqual(idToken.Nonce, tx.nonce) {
		log.Warn().Msg("OIDC ID token nonce mismatch")
		renderError(http.StatusUnauthorized, "Invalid sign-in nonce. Please try again.", tx.next)
		return
	}

	var claims oidcClaims
	if err := idToken.Claims(&claims); err != nil {
		log.Warn().Err(err).Msg("OIDC ID token claims parse failed")
		renderError(http.StatusUnauthorized, "Unable to read identity token claims.", tx.next)
		return
	}
	if claims.Subject == "" {
		claims.Subject = idToken.Subject
	}

	if !a.oidc.isAllowed(claims) {
		log.Warn().
			Str("sub", claims.Subject).
			Str("preferred_username", claims.PreferredUsername).
			Str("email", claims.Email).
			Bool("email_verified", claims.EmailVerified).
			Msg("OIDC account denied by allowlist")
		renderError(http.StatusForbidden, "Your account is not authorized to access Neko Rooms management.", a.root())
		return
	}

	username := oidcSessionUsername(claims)
	if username == "" {
		renderError(http.StatusUnauthorized, "Identity token is missing a subject identifier.", tx.next)
		return
	}

	if err := a.createSessionForUser(w, r, username); err != nil {
		http.Error(w, "unable to create management session", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, a.safeNext(tx.next), http.StatusSeeOther)
}

func (a *adminAuth) loggedOut(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if a.mode != "oidc" {
		http.Redirect(w, r, a.root(), http.StatusSeeOther)
		return
	}
	a.messagePage(w, http.StatusOK, oidcMessageView{
		Title:          "Signed out",
		Heading:        "neko-rooms · Signed out",
		Message:        "You have been signed out of Neko Rooms management.",
		PrimaryLabel:   "Sign in with SSO",
		PrimaryURL:     a.oidcLoginURL(),
		SecondaryLabel: "Sign in with local credentials",
		SecondaryURL:   a.localFallbackURL(a.root()),
	})
}

//go:embed admin_auth_message.html
var adminMessageHTML string

var adminMessageTemplate = template.Must(template.New("admin-message").Parse(adminMessageHTML))

type oidcMessageView struct {
	Title          string
	Heading        string
	Message        string
	Error          string
	PrimaryLabel   string
	PrimaryURL     string
	SecondaryLabel string
	SecondaryURL   string
}

func (a *adminAuth) messagePage(w http.ResponseWriter, status int, view oidcMessageView) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = adminMessageTemplate.Execute(w, view)
}
