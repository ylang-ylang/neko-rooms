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

	t.Run("unprefixed takes precedence over prefixed and flag overrides both", func(t *testing.T) {
		viper.Reset()
		t.Cleanup(viper.Reset)
		t.Setenv("APPROVAL_HUB_URL", "https://standard.example.test")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_URL", "https://prefixed.example.test")
		t.Setenv("APPROVAL_HUB_SECRET", "standard-secret")
		t.Setenv("NEKO_ROOMS_APPROVAL_HUB_SECRET", "prefixed-secret")
		viper.SetEnvPrefix("NEKO_ROOMS")
		viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		viper.AutomaticEnv()
		cmd := &cobra.Command{}
		cfg := &Server{}
		if err := cfg.Init(cmd); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://standard.example.test" || cfg.ApprovalHub.Secret != "standard-secret" {
			t.Fatalf("expected standard env vars to take precedence, got %+v", cfg.ApprovalHub)
		}
		if err := cmd.PersistentFlags().Set("approval.hub.url", "https://flag.example.test"); err != nil {
			t.Fatal(err)
		}
		cfg.Set()
		if cfg.ApprovalHub.URL != "https://flag.example.test" {
			t.Fatalf("expected CLI flag to override env var, got %q", cfg.ApprovalHub.URL)
		}
	})
}
