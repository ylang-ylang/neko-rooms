package config

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestAgentPublicURLFromEnvironment(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv("NEKO_ROOMS_AGENT_PUBLIC_URL", "https://cdp.example.test/rooms/")
	viper.SetEnvPrefix("NEKO_ROOMS")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()
	config := &Server{}
	if err := config.Init(&cobra.Command{}); err != nil {
		t.Fatal(err)
	}
	config.Set()
	if config.AgentPublicURL != "https://cdp.example.test/rooms/" {
		t.Fatalf("unexpected Agent public URL %q", config.AgentPublicURL)
	}
}

func TestApprovalHubConfigFromEnvironmentAndFlags(t *testing.T) {
	t.Run("defaults when unconfigured", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cfg := &Server{}
		if err := cfg.Init(&cobra.Command{}); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "" || cfg.ApprovalHub.Secret != "" {
			t.Fatalf("expected empty URL/secret when unset, got %+v", cfg.ApprovalHub)
		}
		if cfg.ApprovalHub.ServiceID != "neko" {
			t.Fatalf("expected default service_id 'neko', got %q", cfg.ApprovalHub.ServiceID)
		}
	})

	t.Run("primary SEALAUTH env vars", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		t.Setenv("SEALAUTH_URL", "https://sealauth.example.test")
		t.Setenv("SEALAUTH_SERVICE_ID", "neko-sealauth")
		t.Setenv("SEALAUTH_SECRET", "whsec_c2VhbGF1dGg=")
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cfg := &Server{}
		if err := cfg.Init(&cobra.Command{}); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://sealauth.example.test" ||
			cfg.ApprovalHub.ServiceID != "neko-sealauth" ||
			cfg.ApprovalHub.Secret != "whsec_c2VhbGF1dGg=" {
			t.Fatalf("unexpected SEALAUTH config: %+v", cfg.ApprovalHub)
		}
	})

	t.Run("standard unprefixed env vars", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		t.Setenv("APPROVAL_HUB_URL", "https://hub.example.test")
		t.Setenv("APPROVAL_HUB_SERVICE_ID", "neko-prod")
		t.Setenv("APPROVAL_HUB_SECRET", "whsec_dGVzdHNlY3JldA==")
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cfg := &Server{}
		if err := cfg.Init(&cobra.Command{}); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://hub.example.test" ||
			cfg.ApprovalHub.ServiceID != "neko-prod" ||
			cfg.ApprovalHub.Secret != "whsec_dGVzdHNlY3JldA==" {
			t.Fatalf("unexpected unprefixed approval hub config: %+v", cfg.ApprovalHub)
		}
	})

	t.Run("prefixed NEKO_ROOMS env vars", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_URL", "https://prefixed.example.test")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_SERVICE_ID", "neko-prefixed")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_SECRET", "raw-secret-value")
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cfg := &Server{}
		if err := cfg.Init(&cobra.Command{}); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://prefixed.example.test" ||
			cfg.ApprovalHub.ServiceID != "neko-prefixed" ||
			cfg.ApprovalHub.Secret != "raw-secret-value" {
			t.Fatalf("unexpected prefixed approval hub config: %+v", cfg.ApprovalHub)
		}
	})

	t.Run("precedence: flag > SEALAUTH_* > APPROVAL_HUB_* > NEKO_ROOMS_APPROVAL_HUB_* > config file", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.SetConfigType("yaml")
		if err := viper.ReadConfig(strings.NewReader("approval:\n  hub:\n    url: https://file.example.test\n    service_id: neko-file\n    secret: file-secret\n")); err != nil {
			t.Fatal(err)
		}
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cmd := &cobra.Command{}
		cfg := &Server{}
		if err := cfg.Init(cmd); err != nil {
			t.Fatal(err)
		}

		// Config file alone
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://file.example.test" || cfg.ApprovalHub.ServiceID != "neko-file" || cfg.ApprovalHub.Secret != "file-secret" {
			t.Fatalf("expected config file values, got %+v", cfg.ApprovalHub)
		}

		// NEKO_ROOMS_APPROVAL_HUB_* overrides config file
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_URL", "https://prefixed.example.test")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_SERVICE_ID", "neko-prefixed")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_SECRET", "prefixed-secret")
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://prefixed.example.test" || cfg.ApprovalHub.ServiceID != "neko-prefixed" || cfg.ApprovalHub.Secret != "prefixed-secret" {
			t.Fatalf("expected NEKO_ROOMS_APPROVAL_HUB_* to override config file, got %+v", cfg.ApprovalHub)
		}

		// APPROVAL_HUB_* overrides NEKO_ROOMS_APPROVAL_HUB_*
		t.Setenv("APPROVAL_HUB_URL", "https://standard.example.test")
		t.Setenv("APPROVAL_HUB_SERVICE_ID", "neko-standard")
		t.Setenv("APPROVAL_HUB_SECRET", "standard-secret")
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://standard.example.test" || cfg.ApprovalHub.ServiceID != "neko-standard" || cfg.ApprovalHub.Secret != "standard-secret" {
			t.Fatalf("expected APPROVAL_HUB_* to override NEKO_ROOMS_APPROVAL_HUB_*, got %+v", cfg.ApprovalHub)
		}

		// SEALAUTH_* overrides APPROVAL_HUB_* and NEKO_ROOMS_APPROVAL_HUB_*
		t.Setenv("SEALAUTH_URL", "https://sealauth.example.test")
		t.Setenv("SEALAUTH_SERVICE_ID", "neko-sealauth")
		t.Setenv("SEALAUTH_SECRET", "sealauth-secret")
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://sealauth.example.test" || cfg.ApprovalHub.ServiceID != "neko-sealauth" || cfg.ApprovalHub.Secret != "sealauth-secret" {
			t.Fatalf("expected SEALAUTH_* to override APPROVAL_HUB_*, got %+v", cfg.ApprovalHub)
		}

		// CLI flag overrides SEALAUTH_* and all env vars
		if err := cmd.PersistentFlags().Set("approval.hub.url", "https://flag.example.test"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.PersistentFlags().Set("approval.hub.service_id", "neko-flag"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.PersistentFlags().Set("approval.hub.secret", "flag-secret"); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://flag.example.test" || cfg.ApprovalHub.ServiceID != "neko-flag" || cfg.ApprovalHub.Secret != "flag-secret" {
			t.Fatalf("expected CLI flags to override SEALAUTH_*, got %+v", cfg.ApprovalHub)
		}
	})
}
