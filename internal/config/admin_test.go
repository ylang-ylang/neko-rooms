package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func boolPtr(v bool) *bool { return &v }

func TestAdminAuthenticationMode(t *testing.T) {
	validOIDC := AdminOIDC{
		Issuer:          "https://auth.cn.csylang.cn",
		ClientID:        "neko-rooms",
		AllowedSubjects: []string{"ylang"},
	}
	for _, test := range []struct {
		name    string
		admin   Admin
		mode    string
		invalid bool
	}{
		{"struct compatibility", Admin{Username: "owner", Password: "secret"}, "basic", false},
		{"configured form", Admin{AuthMode: "form", Username: "owner", Password: "secret"}, "form", false},
		{"explicit basic", Admin{AuthMode: "basic", Username: "owner", Password: "secret"}, "basic", false},
		{"no credentials", Admin{AuthMode: "form"}, "none", false},
		{"legacy no credentials", Admin{}, "none", false},
		{"proxy precedence", Admin{AuthMode: "form", ProxyAuth: "http://auth.test/", Username: "ignored"}, "proxy", false},
		{"proxy precedence over oidc", Admin{AuthMode: "oidc", ProxyAuth: "http://auth.test/"}, "proxy", false},
		{"username only", Admin{AuthMode: "form", Username: "owner"}, "", true},
		{"password only", Admin{AuthMode: "form", Password: "secret"}, "", true},
		{"partial legacy", Admin{Username: "owner"}, "", true},
		{"unknown mode", Admin{AuthMode: "typo"}, "", true},
		{"unknown with proxy", Admin{AuthMode: "typo", ProxyAuth: "http://auth.test/"}, "", true},
		{"valid oidc without local fallback creds", Admin{AuthMode: "oidc", OIDC: validOIDC}, "oidc", false},
		{"valid oidc with local fallback creds", Admin{AuthMode: "oidc", Username: "admin", Password: "secret", OIDC: validOIDC}, "oidc", false},
		{"valid oidc with internal base and redirect", Admin{AuthMode: "oidc", OIDC: AdminOIDC{
			Issuer:          "https://auth.cn.csylang.cn",
			InternalBaseURL: "http://192.168.202.11:8123",
			RedirectURL:     "https://neko.cn.csylang.uk/manage/auth/oidc/callback",
			ClientID:        "neko-rooms",
			AllowedEmails:   []string{"ylangylangcn@gmail.com"},
		}}, "oidc", false},
		{"oidc missing issuer", Admin{AuthMode: "oidc", OIDC: AdminOIDC{ClientID: "neko-rooms", AllowedSubjects: []string{"ylang"}}}, "", true},
		{"oidc invalid issuer", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "ftp://auth.test", ClientID: "neko-rooms", AllowedSubjects: []string{"ylang"}}}, "", true},
		{"oidc invalid internal base", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "https://auth.test", InternalBaseURL: "not-a-url", ClientID: "neko-rooms", AllowedSubjects: []string{"ylang"}}}, "", true},
		{"oidc invalid redirect url", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "https://auth.test", RedirectURL: "https://neko.test/cb?foo=1", ClientID: "neko-rooms", AllowedSubjects: []string{"ylang"}}}, "", true},
		{"oidc missing client id", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "https://auth.test", AllowedSubjects: []string{"ylang"}}}, "", true},
		{"oidc empty allowlists fail closed", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "https://auth.test", ClientID: "neko-rooms"}}, "", true},
		{"oidc whitespace-only allowlists fail closed", Admin{AuthMode: "oidc", OIDC: AdminOIDC{Issuer: "https://auth.test", ClientID: "neko-rooms", AllowedSubjects: []string{" , "}}}, "", true},
		{"oidc partial local credentials rejected", Admin{AuthMode: "oidc", Username: "admin", OIDC: validOIDC}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode, err := test.admin.AuthenticationMode()
			if (err != nil) != test.invalid || mode != test.mode {
				t.Fatalf("got mode=%q err=%v, want mode=%q invalid=%v", mode, err, test.mode, test.invalid)
			}
		})
	}
}

func newServerConfig(t *testing.T) (*Server, *cobra.Command) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetEnvPrefix("NEKO_ROOMS")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()
	cfg := &Server{}
	cmd := &cobra.Command{}
	if err := cfg.Init(cmd); err != nil {
		t.Fatal(err)
	}
	return cfg, cmd
}

func TestConfiguredAdminDefaultsToForm(t *testing.T) {
	cfg, _ := newServerConfig(t)
	cfg.Set()
	if cfg.Admin.AuthMode != "form" || cfg.Admin.Username != "" || cfg.Admin.Password != "" {
		t.Fatalf("unconfigured defaults: %+v", cfg.Admin)
	}
	mode, err := cfg.Admin.AuthenticationMode()
	if err != nil || mode != "none" {
		t.Fatalf("unconfigured server should deliberately remain unauthenticated: %q %v", mode, err)
	}
	t.Setenv("NEKO_ROOMS_ADMIN_PASSWORD", "configured-secret")
	cfg.Set()
	if cfg.Admin.Username != "admin" {
		t.Fatal("password-only config lost implicit admin username")
	}
	mode, err = cfg.Admin.AuthenticationMode()
	if err != nil || mode != "form" {
		t.Fatalf("configured credentials did not default to form: %q %v", mode, err)
	}
}

func TestEmptyConfiguredAdminAuthModeStillUsesForm(t *testing.T) {
	cfg, _ := newServerConfig(t)
	viper.Set("admin.auth_mode", "")
	viper.Set("admin.password", "configured-secret")
	cfg.Set()
	if mode, err := cfg.Admin.AuthenticationMode(); err != nil || mode != "form" {
		t.Fatalf("empty configured auth mode must not select legacy Basic: %q %v", mode, err)
	}
}

func TestAdminAuthModeEnvironmentAndFlag(t *testing.T) {
	cfg, cmd := newServerConfig(t)
	t.Setenv("NEKO_ROOMS_ADMIN_USERNAME", "existing-owner")
	t.Setenv("NEKO_ROOMS_ADMIN_PASSWORD", "existing-secret")
	t.Setenv("NEKO_ROOMS_ADMIN_AUTH_MODE", "basic")
	cfg.Set()
	mode, err := cfg.Admin.AuthenticationMode()
	if err != nil || mode != "basic" || cfg.Admin.Username != "existing-owner" || cfg.Admin.Password != "existing-secret" {
		t.Fatalf("existing credentials / env auth mode not honored: %q %v", mode, err)
	}
	if err := cmd.PersistentFlags().Set("admin.auth_mode", "form"); err != nil {
		t.Fatal(err)
	}
	cfg.Set()
	if cfg.Admin.AuthMode != "form" {
		t.Fatal("explicit CLI flag did not take precedence")
	}
}

func TestInvalidConfiguredAdminFailsClearly(t *testing.T) {
	for _, values := range []map[string]string{
		{"admin.username": "owner"},
		{"admin.username": "", "admin.password": "secret"},
		{"admin.auth_mode": "unknown"},
		{"admin.auth_mode": "oidc", "admin.oidc.issuer": "https://auth.cn.csylang.cn", "admin.oidc.client_id": "neko"},
		{"admin.auth_mode": "oidc", "admin.oidc.issuer": "https://auth.cn.csylang.cn", "admin.oidc.allowed_subjects": "ylang"},
		{"admin.auth_mode": "oidc", "admin.oidc.client_id": "neko", "admin.oidc.allowed_subjects": "ylang"},
	} {
		t.Run("invalid", func(t *testing.T) {
			cfg, _ := newServerConfig(t)
			for key, value := range values {
				viper.Set(key, value)
			}
			defer func() {
				if recovered := recover(); recovered == nil || !strings.Contains(recovered.(error).Error(), "invalid admin authentication configuration") {
					t.Fatalf("invalid configuration did not fail clearly: %v", recovered)
				}
			}()
			cfg.Set()
		})
	}
}

func TestAdminOIDCEnvironmentConfigAndSecretFile(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "oidc-secret")
	if err := os.WriteFile(secretFile, []byte("  file-secret-value\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, _ := newServerConfig(t)
	t.Setenv("NEKO_ROOMS_ADMIN_AUTH_MODE", "oidc")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_ISSUER", "https://auth.cn.csylang.cn")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_INTERNAL_BASE_URL", "http://192.168.202.11:8123")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_CLIENT_ID", "neko-rooms")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_CLIENT_SECRET_FILE", secretFile)
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_REDIRECT_URL", "https://neko.cn.csylang.uk/manage/auth/oidc/callback")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_ALLOWED_SUBJECTS", "ylang, backup-admin")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_ALLOWED_EMAILS", "ylangylangcn@gmail.com")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_ALLOWED_USERNAMES", "ylang")
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_SCOPES", "profile,email")
	cfg.Set()

	mode, err := cfg.Admin.AuthenticationMode()
	if err != nil || mode != "oidc" {
		t.Fatalf("got mode=%q err=%v, want oidc", mode, err)
	}
	if cfg.Admin.Username != "" || cfg.Admin.Password != "" {
		t.Fatalf("OIDC-only config should leave local credentials empty: user=%q", cfg.Admin.Username)
	}
	if cfg.Admin.OIDCLocalFallbackEnabled() {
		t.Fatal("local fallback should be inactive when local username/password are unset")
	}
	if !cfg.Admin.OIDC.LocalFallbackEnabled() {
		t.Fatal("NEKO_ROOMS_ADMIN_OIDC_LOCAL_FALLBACK should default to true")
	}
	secret, err := cfg.Admin.OIDC.ResolveClientSecret()
	if err != nil || secret != "file-secret-value" {
		t.Fatalf("ResolveClientSecret() = %q, %v; want file-secret-value", secret, err)
	}
	if !reflect.DeepEqual(cfg.Admin.OIDC.AllowedSubjects, []string{"ylang", "backup-admin"}) {
		t.Fatalf("AllowedSubjects = %#v", cfg.Admin.OIDC.AllowedSubjects)
	}
	if !reflect.DeepEqual(cfg.Admin.OIDC.AllowedEmails, []string{"ylangylangcn@gmail.com"}) {
		t.Fatalf("AllowedEmails = %#v", cfg.Admin.OIDC.AllowedEmails)
	}
	if !reflect.DeepEqual(cfg.Admin.OIDC.AllowedUsernames, []string{"ylang"}) {
		t.Fatalf("AllowedUsernames = %#v", cfg.Admin.OIDC.AllowedUsernames)
	}
	// EffectiveScopes prepends openid if omitted.
	if !reflect.DeepEqual(cfg.Admin.OIDC.EffectiveScopes(), []string{"openid", "profile", "email"}) {
		t.Fatalf("EffectiveScopes = %#v", cfg.Admin.OIDC.EffectiveScopes())
	}

	// Enabling local password activates ?local=1 fallback unless LOCAL_FALLBACK=false.
	t.Setenv("NEKO_ROOMS_ADMIN_PASSWORD", "local-pass")
	cfg.Set()
	if !cfg.Admin.OIDCLocalFallbackEnabled() {
		t.Fatal("local fallback should be active when local credentials are configured")
	}
	t.Setenv("NEKO_ROOMS_ADMIN_OIDC_LOCAL_FALLBACK", "false")
	cfg.Set()
	if cfg.Admin.OIDCLocalFallbackEnabled() {
		t.Fatal("NEKO_ROOMS_ADMIN_OIDC_LOCAL_FALLBACK=false did not disable local fallback")
	}

	// Missing secret file fails closed when CLIENT_SECRET is empty.
	bad := Admin{
		AuthMode: "oidc",
		OIDC: AdminOIDC{
			Issuer:           "https://auth.cn.csylang.cn",
			ClientID:         "neko-rooms",
			ClientSecretFile: filepath.Join(t.TempDir(), "does-not-exist"),
			AllowedSubjects:  []string{"ylang"},
		},
	}
	if _, err := bad.AuthenticationMode(); err == nil {
		t.Fatal("missing client_secret_file should fail closed")
	}
	if !(AdminOIDC{LocalFallback: boolPtr(true)}).LocalFallbackEnabled() || (AdminOIDC{LocalFallback: boolPtr(false)}).LocalFallbackEnabled() {
		t.Fatal("LocalFallbackEnabled did not honor explicit bool pointer")
	}
}
