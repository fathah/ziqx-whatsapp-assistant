package main

import "testing"

func TestVerificationRequiresOptIn(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "test-admin-password")
	t.Setenv("AUTH_ENABLED", "")
	t.Setenv("AUTH_API_TOKEN", "test-verification-token-long-enough")
	t.Setenv("AUTH_WHATSAPP_PHONE", "+15551234567")
	t.Setenv("META_PHONE_NUMBER_ID", "123")
	t.Setenv("META_WABA_ID", "456")
	t.Setenv("META_APP_SECRET", "test-app-secret")
	t.Setenv("META_WEBHOOK_VERIFY_TOKEN", "test-hook-token")
	t.Setenv("AUTH_KEYWORD", "zlogin")
	t.Setenv("AUTH_API_LISTEN", "127.0.0.1:18081")
	t.Setenv("WEBHOOK_LISTEN", "127.0.0.1:18082")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.authEnabled || cfg.authPhone != "" || cfg.apiAddr != "" || cfg.webhookAddr != "" {
		t.Fatal("verification configuration activated without opt-in")
	}

	t.Setenv("AUTH_ENABLED", "true")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.authEnabled || cfg.authKeyword != "ZLOGIN" || cfg.apiAddr != "127.0.0.1:18081" || cfg.webhookAddr != "127.0.0.1:18082" {
		t.Fatal("explicit opt-in did not activate the configured verification endpoints")
	}
}

func TestAuthCallbackConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "test-admin-password")
	t.Setenv("AUTH_ENABLED", "false")
	t.Setenv("ZAUTH_CALLBACK_ENDPOINT", "")
	t.Setenv("WHATSAPP_AUTH_BOT_TOKEN", "")

	if cfg, err := loadConfig(); err != nil || cfg.authCallback != nil {
		t.Fatalf("callback should be disabled without configuration: %v", err)
	}
	t.Setenv("ZAUTH_CALLBACK_ENDPOINT", "https://example.com/auth/whatsapp")
	if _, err := loadConfig(); err == nil {
		t.Fatal("callback configuration accepted a missing token")
	}
	t.Setenv("WHATSAPP_AUTH_BOT_TOKEN", "test-token")
	if cfg, err := loadConfig(); err != nil || cfg.authCallback == nil || cfg.authEnabled {
		t.Fatalf("callback should work independently of the verification API: %v", err)
	}
}
