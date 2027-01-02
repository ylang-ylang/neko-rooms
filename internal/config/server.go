package config

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

type ApprovalHub struct {
	URL       string
	ServiceID string
	Secret    string
}

type AdminOIDC struct {
	Issuer           string
	InternalBaseURL  string
	ClientID         string
	ClientSecret     string
	ClientSecretFile string
	RedirectURL      string
	AllowedSubjects  []string
	AllowedEmails    []string
	AllowedUsernames []string
	Scopes           []string
	LocalFallback    *bool
}

// LocalFallbackEnabled reports whether emergency ?local=1 fallback is permitted
// by configuration. A nil LocalFallback defaults to true.
func (o AdminOIDC) LocalFallbackEnabled() bool {
	return o.LocalFallback == nil || *o.LocalFallback
}

// ResolveClientSecret returns the configured OIDC client secret, falling back
// to reading and trimming ClientSecretFile when ClientSecret is empty.
func (o AdminOIDC) ResolveClientSecret() (string, error) {
	if secret := strings.TrimSpace(o.ClientSecret); secret != "" {
		return secret, nil
	}
	secretFile := strings.TrimSpace(o.ClientSecretFile)
	if secretFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(secretFile)
	if err != nil {
		return "", fmt.Errorf("cannot read admin.oidc.client_secret_file: %w", err)
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		return "", fmt.Errorf("admin.oidc.client_secret_file is empty")
	}
	return secret, nil
}

// EffectiveScopes returns the deduplicated OIDC scope list, defaulting to
// ["openid", "profile", "email"] and always including "openid".
func (o AdminOIDC) EffectiveScopes() []string {
	scopes := normalizeStringList(o.Scopes, true)
	if len(scopes) == 0 {
		return []string{"openid", "profile", "email"}
	}
	hasOpenID := false
	for _, s := range scopes {
		if s == "openid" {
			hasOpenID = true
			break
		}
	}
	if !hasOpenID {
		scopes = append([]string{"openid"}, scopes...)
	}
	return scopes
}

type Admin struct {
	Static           string
	PathPrefix       string
	ProxyAuth        string
	AuthMode         string
	Username         string
	Password         string
	SessionTTL       time.Duration
	SessionStorePath string
	OIDC             AdminOIDC
}

// OIDCLocalFallbackEnabled reports whether ?local=1 form login is active in
// OIDC mode (enabled by config AND both local username and password are set).
func (a Admin) OIDCLocalFallbackEnabled() bool {
	return a.OIDC.LocalFallbackEnabled() && a.Username != "" && a.Password != ""
}

func validateAdminHTTPURL(name, raw string) error {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%s must be a valid http(s) URL without credentials, query, or fragment", name)
	}
	return nil
}

func normalizeStringList(items []string, splitSpaces bool) []string {
	var out []string
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		var parts []string
		if splitSpaces {
			parts = strings.FieldsFunc(item, func(r rune) bool {
				return r == ',' || unicode.IsSpace(r)
			})
		} else {
			parts = strings.Split(item, ",")
		}
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, ok := seen[part]; ok {
				continue
			}
			seen[part] = struct{}{}
			out = append(out, part)
		}
	}
	return out
}

func parseViperStringList(key string, splitSpaces bool) []string {
	raw := viper.Get(key)
	switch v := raw.(type) {
	case nil:
		return nil
	case string:
		return normalizeStringList([]string{v}, splitSpaces)
	case []string:
		return normalizeStringList(v, splitSpaces)
	case []any:
		items := make([]string, 0, len(v))
		for _, elem := range v {
			if elem == nil {
				continue
			}
			items = append(items, fmt.Sprint(elem))
		}
		return normalizeStringList(items, splitSpaces)
	default:
		return normalizeStringList([]string{fmt.Sprint(v)}, splitSpaces)
	}
}

// AuthenticationMode resolves the effective manager authentication mode. The
// empty struct value retains Basic auth for existing Go callers; configured
// servers default to form auth instead. Proxy authentication takes precedence.
func (a Admin) AuthenticationMode() (string, error) {
	if a.AuthMode != "" && a.AuthMode != "form" && a.AuthMode != "basic" && a.AuthMode != "oidc" {
		return "", fmt.Errorf("unknown admin.auth_mode %q: expected form, basic, or oidc", a.AuthMode)
	}
	if a.ProxyAuth != "" {
		return "proxy", nil
	}
	if a.AuthMode == "oidc" {
		if (a.Username == "") != (a.Password == "") {
			return "", fmt.Errorf("admin.username and admin.password must both be configured, or both omitted")
		}
		if strings.TrimSpace(a.OIDC.Issuer) == "" {
			return "", fmt.Errorf("admin.oidc.issuer is required when admin.auth_mode=oidc")
		}
		if err := validateAdminHTTPURL("admin.oidc.issuer", a.OIDC.Issuer); err != nil {
			return "", err
		}
		if strings.TrimSpace(a.OIDC.InternalBaseURL) != "" {
			if err := validateAdminHTTPURL("admin.oidc.internal_base_url", a.OIDC.InternalBaseURL); err != nil {
				return "", err
			}
		}
		if strings.TrimSpace(a.OIDC.RedirectURL) != "" {
			if err := validateAdminHTTPURL("admin.oidc.redirect_url", a.OIDC.RedirectURL); err != nil {
				return "", err
			}
		}
		if strings.TrimSpace(a.OIDC.ClientID) == "" {
			return "", fmt.Errorf("admin.oidc.client_id is required when admin.auth_mode=oidc")
		}
		if strings.TrimSpace(a.OIDC.ClientSecret) == "" && strings.TrimSpace(a.OIDC.ClientSecretFile) != "" {
			if _, err := a.OIDC.ResolveClientSecret(); err != nil {
				return "", err
			}
		}
		if len(normalizeStringList(a.OIDC.AllowedSubjects, false)) == 0 &&
			len(normalizeStringList(a.OIDC.AllowedEmails, false)) == 0 &&
			len(normalizeStringList(a.OIDC.AllowedUsernames, false)) == 0 {
			return "", fmt.Errorf("admin.oidc requires at least one non-empty allowlist (allowed_subjects, allowed_emails, or allowed_usernames)")
		}
		return "oidc", nil
	}
	if a.Username == "" && a.Password == "" {
		return "none", nil
	}
	if a.Username == "" || a.Password == "" {
		return "", fmt.Errorf("admin.username and admin.password must both be configured, or both omitted")
	}
	if a.AuthMode == "form" {
		return "form", nil
	}
	return "basic", nil
}

type Server struct {
	Cert    string
	Key     string
	Bind    string
	Proxy   bool
	CORS    bool
	PProf   bool
	Metrics bool

	AgentPublicURL string
	ApprovalHub    ApprovalHub
	Admin          Admin

	approvalHubURLFlag       *pflag.Flag
	approvalHubServiceIDFlag *pflag.Flag
	approvalHubSecretFlag    *pflag.Flag
}

func (s *Server) Init(cmd *cobra.Command) error {
	cmd.PersistentFlags().String("bind", "127.0.0.1:8080", "address/port/socket to serve neko_rooms")
	if err := viper.BindPFlag("bind", cmd.PersistentFlags().Lookup("bind")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("cert", "", "path to the SSL cert used to secure the neko_rooms server")
	if err := viper.BindPFlag("cert", cmd.PersistentFlags().Lookup("cert")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("key", "", "path to the SSL key used to secure the neko_rooms server")
	if err := viper.BindPFlag("key", cmd.PersistentFlags().Lookup("key")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("proxy", false, "trust reverse proxy headers")
	if err := viper.BindPFlag("proxy", cmd.PersistentFlags().Lookup("proxy")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("cors", false, "enable CORS")
	if err := viper.BindPFlag("cors", cmd.PersistentFlags().Lookup("cors")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("pprof", false, "enable pprof endpoint available at /debug/pprof")
	if err := viper.BindPFlag("pprof", cmd.PersistentFlags().Lookup("pprof")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("metrics", false, "enable metrics endpoint available at /metrics")
	if err := viper.BindPFlag("metrics", cmd.PersistentFlags().Lookup("metrics")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("agent.public_url", "", "public Agent CDP prefix, e.g. https://cdp.example.test/room/ (otherwise infer from request headers)")
	if err := viper.BindPFlag("agent.public_url", cmd.PersistentFlags().Lookup("agent.public_url")); err != nil {
		return err
	}

	// Approval Hub Adapter

	cmd.PersistentFlags().String("approval.hub.url", "", "Approval Hub (SealAuth) base URL for outbound approval events, e.g. http://127.0.0.1:28780")
	s.approvalHubURLFlag = cmd.PersistentFlags().Lookup("approval.hub.url")
	if err := viper.BindPFlag("approval.hub.url", s.approvalHubURLFlag); err != nil {
		return err
	}
	if err := viper.BindEnv("approval.hub.url", "SEALAUTH_URL", "APPROVAL_HUB_URL", "NEKO_ROOMS_APPROVAL_HUB_URL"); err != nil {
		return err
	}

	cmd.PersistentFlags().String("approval.hub.service_id", "neko", "service identifier sent to Approval Hub in x-approval-service")
	s.approvalHubServiceIDFlag = cmd.PersistentFlags().Lookup("approval.hub.service_id")
	if err := viper.BindPFlag("approval.hub.service_id", s.approvalHubServiceIDFlag); err != nil {
		return err
	}
	if err := viper.BindEnv("approval.hub.service_id", "SEALAUTH_SERVICE_ID", "APPROVAL_HUB_SERVICE_ID", "NEKO_ROOMS_APPROVAL_HUB_SERVICE_ID"); err != nil {
		return err
	}

	cmd.PersistentFlags().String("approval.hub.secret", "", "shared HMAC-SHA256 secret for Approval Adapter Protocol v1 (whsec_<base64> or raw UTF-8)")
	s.approvalHubSecretFlag = cmd.PersistentFlags().Lookup("approval.hub.secret")
	if err := viper.BindPFlag("approval.hub.secret", s.approvalHubSecretFlag); err != nil {
		return err
	}
	if err := viper.BindEnv("approval.hub.secret", "SEALAUTH_SECRET", "APPROVAL_HUB_SECRET", "NEKO_ROOMS_APPROVAL_HUB_SECRET"); err != nil {
		return err
	}

	// Admin

	cmd.PersistentFlags().String("admin.static", "", "path to neko_rooms admin client files to serve")
	if err := viper.BindPFlag("admin.static", cmd.PersistentFlags().Lookup("admin.static")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.path_prefix", "/", "path prefix for admin client and API")
	if err := viper.BindPFlag("admin.path_prefix", cmd.PersistentFlags().Lookup("admin.path_prefix")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.proxy_auth", "", "require auth: proxy authentication URL, only allow if it returns 200")
	if err := viper.BindPFlag("admin.proxy_auth", cmd.PersistentFlags().Lookup("admin.proxy_auth")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.auth_mode", "form", "admin authentication: form (session login), oidc (OpenID Connect SSO), or basic (legacy browser prompt); proxy_auth takes precedence")
	if err := viper.BindPFlag("admin.auth_mode", cmd.PersistentFlags().Lookup("admin.auth_mode")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.username", "admin", "require auth: admin username")
	if err := viper.BindPFlag("admin.username", cmd.PersistentFlags().Lookup("admin.username")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.password", "", "require auth: admin password")
	if err := viper.BindPFlag("admin.password", cmd.PersistentFlags().Lookup("admin.password")); err != nil {
		return err
	}

	cmd.PersistentFlags().Duration("admin.session_ttl", 30*24*time.Hour, "sliding lifetime for persistent owner web sessions")
	if err := viper.BindPFlag("admin.session_ttl", cmd.PersistentFlags().Lookup("admin.session_ttl")); err != nil {
		return err
	}

	// Admin OIDC

	cmd.PersistentFlags().String("admin.oidc.issuer", "", "OIDC issuer URL (e.g. https://auth.cn.csylang.cn)")
	if err := viper.BindPFlag("admin.oidc.issuer", cmd.PersistentFlags().Lookup("admin.oidc.issuer")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.internal_base_url", "", "optional internal base URL for OIDC discovery, token exchange, and JWKS backchannel requests")
	if err := viper.BindPFlag("admin.oidc.internal_base_url", cmd.PersistentFlags().Lookup("admin.oidc.internal_base_url")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.client_id", "", "OIDC client ID")
	if err := viper.BindPFlag("admin.oidc.client_id", cmd.PersistentFlags().Lookup("admin.oidc.client_id")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.client_secret", "", "OIDC client secret")
	if err := viper.BindPFlag("admin.oidc.client_secret", cmd.PersistentFlags().Lookup("admin.oidc.client_secret")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.client_secret_file", "", "optional path to a file containing the OIDC client secret (used when admin.oidc.client_secret is empty)")
	if err := viper.BindPFlag("admin.oidc.client_secret_file", cmd.PersistentFlags().Lookup("admin.oidc.client_secret_file")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.redirect_url", "", "optional explicit OIDC callback URL (defaults to <request-origin><admin.path_prefix>/auth/oidc/callback)")
	if err := viper.BindPFlag("admin.oidc.redirect_url", cmd.PersistentFlags().Lookup("admin.oidc.redirect_url")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.allowed_subjects", "", "comma-separated list of allowed OIDC sub claims")
	if err := viper.BindPFlag("admin.oidc.allowed_subjects", cmd.PersistentFlags().Lookup("admin.oidc.allowed_subjects")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.allowed_emails", "", "comma-separated list of allowed OIDC email claims (requires email_verified=true)")
	if err := viper.BindPFlag("admin.oidc.allowed_emails", cmd.PersistentFlags().Lookup("admin.oidc.allowed_emails")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.allowed_usernames", "", "comma-separated list of allowed OIDC preferred_username claims")
	if err := viper.BindPFlag("admin.oidc.allowed_usernames", cmd.PersistentFlags().Lookup("admin.oidc.allowed_usernames")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("admin.oidc.scopes", "openid,profile,email", "comma- or space-separated OIDC scopes")
	if err := viper.BindPFlag("admin.oidc.scopes", cmd.PersistentFlags().Lookup("admin.oidc.scopes")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("admin.oidc.local_fallback", true, "allow emergency ?local=1 form login in OIDC mode when local admin username and password are also configured")
	if err := viper.BindPFlag("admin.oidc.local_fallback", cmd.PersistentFlags().Lookup("admin.oidc.local_fallback")); err != nil {
		return err
	}

	return nil
}

func resolveApprovalHubSetting(flag *pflag.Flag, viperKey, fallback string, envNames ...string) string {
	if flag != nil && flag.Changed {
		return flag.Value.String()
	}
	for _, envName := range envNames {
		if v, ok := os.LookupEnv(envName); ok && v != "" {
			return v
		}
	}
	if v := viper.GetString(viperKey); v != "" {
		return v
	}
	return fallback
}

func (s *Server) Set() {
	s.Cert = viper.GetString("cert")
	s.Key = viper.GetString("key")
	s.Bind = viper.GetString("bind")
	s.Proxy = viper.GetBool("proxy")
	s.CORS = viper.GetBool("cors")
	s.PProf = viper.GetBool("pprof")
	s.Metrics = viper.GetBool("metrics")
	s.AgentPublicURL = viper.GetString("agent.public_url")

	s.ApprovalHub.URL = strings.TrimSpace(resolveApprovalHubSetting(
		s.approvalHubURLFlag, "approval.hub.url", "",
		"SEALAUTH_URL", "APPROVAL_HUB_URL", "NEKO_ROOMS_APPROVAL_HUB_URL",
	))
	s.ApprovalHub.ServiceID = strings.TrimSpace(resolveApprovalHubSetting(
		s.approvalHubServiceIDFlag, "approval.hub.service_id", "neko",
		"SEALAUTH_SERVICE_ID", "APPROVAL_HUB_SERVICE_ID", "NEKO_ROOMS_APPROVAL_HUB_SERVICE_ID",
	))
	if s.ApprovalHub.ServiceID == "" {
		s.ApprovalHub.ServiceID = "neko"
	}
	s.ApprovalHub.Secret = resolveApprovalHubSetting(
		s.approvalHubSecretFlag, "approval.hub.secret", "",
		"SEALAUTH_SECRET", "APPROVAL_HUB_SECRET", "NEKO_ROOMS_APPROVAL_HUB_SECRET",
	)

	s.Admin.Static = viper.GetString("admin.static")
	s.Admin.PathPrefix = path.Join("/", path.Clean(viper.GetString("admin.path_prefix")))
	s.Admin.ProxyAuth = viper.GetString("admin.proxy_auth")
	s.Admin.AuthMode = viper.GetString("admin.auth_mode")
	if s.Admin.AuthMode == "" {
		s.Admin.AuthMode = "form"
	}
	s.Admin.Username = viper.GetString("admin.username")
	s.Admin.Password = viper.GetString("admin.password")
	s.Admin.SessionTTL = viper.GetDuration("admin.session_ttl")
	// The implicit username=admin flag default has historically allowed an
	// unconfigured server to run without authentication. Do not mistake it for
	// explicitly configured, incomplete credentials.
	if s.Admin.Password == "" && !viper.IsSet("admin.username") {
		s.Admin.Username = ""
	}
	localFallback := viper.GetBool("admin.oidc.local_fallback")
	s.Admin.OIDC = AdminOIDC{
		Issuer:           strings.TrimSpace(viper.GetString("admin.oidc.issuer")),
		InternalBaseURL:  strings.TrimSpace(viper.GetString("admin.oidc.internal_base_url")),
		ClientID:         strings.TrimSpace(viper.GetString("admin.oidc.client_id")),
		ClientSecret:     strings.TrimSpace(viper.GetString("admin.oidc.client_secret")),
		ClientSecretFile: strings.TrimSpace(viper.GetString("admin.oidc.client_secret_file")),
		RedirectURL:      strings.TrimSpace(viper.GetString("admin.oidc.redirect_url")),
		AllowedSubjects:  parseViperStringList("admin.oidc.allowed_subjects", false),
		AllowedEmails:    parseViperStringList("admin.oidc.allowed_emails", false),
		AllowedUsernames: parseViperStringList("admin.oidc.allowed_usernames", false),
		Scopes:           parseViperStringList("admin.oidc.scopes", true),
		LocalFallback:    &localFallback,
	}
	if _, err := s.Admin.AuthenticationMode(); err != nil {
		panic(fmt.Errorf("invalid admin authentication configuration: %w", err))
	}
}
