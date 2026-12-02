package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"ziqx/whatsapp-assistant/internal/ai"
	"ziqx/whatsapp-assistant/internal/auth"
	"ziqx/whatsapp-assistant/internal/meet"
)

type config struct {
	dataDir, wakeWord                   string
	location                            *time.Location
	adminAddr, apiAddr, webhookAddr     string
	reminderCron, cleanupCron           string
	adminPassword                       string
	adminInsecure                       bool
	authEnabled                         bool
	authAPIKey, authPhone, phoneID      string
	authKeyword                         string
	businessID, appSecret, webhookToken string
	authCallback                        *auth.Callback
	interpreter                         *ai.Client
	calendar                            *meet.Calendar
}

var (
	wakePattern = regexp.MustCompile(`^@[\pL\pN_][\pL\pN_-]{0,31}$`)
	digitsOnly  = regexp.MustCompile(`^[0-9]+$`)
)

func loadConfig() (config, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return config{}, errors.New("could not load .env")
	}
	cfg := config{
		dataDir: env("DATA_DIR", "./data"), wakeWord: env("WAKE_WORD", "@ziqxy"),
		adminAddr: env("ADMIN_LISTEN", "127.0.0.1:8080"), reminderCron: env("REMINDER_CRON", "* * * * *"),
		cleanupCron: env("CLEANUP_CRON", "23 * * * *"), adminPassword: os.Getenv("ADMIN_PASSWORD"),
	}
	if strings.TrimSpace(cfg.adminPassword) == "" {
		return cfg, errors.New("ADMIN_PASSWORD is required")
	}
	if !strings.HasPrefix(cfg.wakeWord, "@") {
		cfg.wakeWord = "@" + cfg.wakeWord
	}
	if !wakePattern.MatchString(cfg.wakeWord) {
		return cfg, errors.New("WAKE_WORD must use letters, digits, underscores or hyphens, with an optional leading @")
	}
	var err error
	cfg.adminInsecure, err = boolEnv("ADMIN_INSECURE_HTTP")
	if err != nil {
		return cfg, err
	}
	cfg.location, err = time.LoadLocation(env("TIMEZONE", "Asia/Kolkata"))
	if err != nil {
		return cfg, fmt.Errorf("TIMEZONE: %w", err)
	}
	cfg.authEnabled, err = boolEnv("AUTH_ENABLED")
	if err != nil {
		return cfg, err
	}
	if cfg.authEnabled {
		cfg.apiAddr = env("AUTH_API_LISTEN", "127.0.0.1:8081")
		cfg.webhookAddr = env("WEBHOOK_LISTEN", "127.0.0.1:8082")
		cfg.authAPIKey = env("AUTH_API_TOKEN", "")
		cfg.authPhone = strings.TrimPrefix(env("AUTH_WHATSAPP_PHONE", ""), "+")
		cfg.phoneID = env("META_PHONE_NUMBER_ID", "")
		cfg.businessID = env("META_WABA_ID", "")
		cfg.appSecret = env("META_APP_SECRET", "")
		cfg.webhookToken = env("META_WEBHOOK_VERIFY_TOKEN", "")
		cfg.authKeyword, err = auth.NormalizeKeyword(env("AUTH_KEYWORD", "ZAUTH"))
		if err != nil {
			return cfg, fmt.Errorf("AUTH_KEYWORD: %w", err)
		}
		if len(cfg.authAPIKey) < 32 || !auth.ValidPhone(cfg.authPhone) || !digitsOnly.MatchString(cfg.phoneID) ||
			!digitsOnly.MatchString(cfg.businessID) || cfg.appSecret == "" || cfg.webhookToken == "" {
			return cfg, errors.New("verification needs AUTH_API_TOKEN (at least 32 characters), AUTH_WHATSAPP_PHONE, META_PHONE_NUMBER_ID, META_WABA_ID, META_APP_SECRET, and META_WEBHOOK_VERIFY_TOKEN")
		}
	}

	callbackURL, callbackToken := env("ZAUTH_CALLBACK_ENDPOINT", ""), env("WHATSAPP_AUTH_BOT_TOKEN", "")
	if (callbackURL == "") != (callbackToken == "") {
		return cfg, errors.New("set ZAUTH_CALLBACK_ENDPOINT and WHATSAPP_AUTH_BOT_TOKEN together")
	}
	if callbackURL != "" {
		if err := validateURL(callbackURL); err != nil {
			return cfg, fmt.Errorf("ZAUTH_CALLBACK_ENDPOINT: %w", err)
		}
		cfg.authCallback = auth.NewCallback(callbackURL, callbackToken)
	}

	calendarClient, calendarSecret := env("GOOGLE_CALENDAR_CLIENT_ID", ""), env("GOOGLE_CALENDAR_CLIENT_SECRET", "")
	calendarRefresh := env("GOOGLE_CALENDAR_REFRESH_TOKEN", "")
	if calendarClient != "" || calendarSecret != "" || calendarRefresh != "" {
		if calendarClient == "" || calendarSecret == "" || calendarRefresh == "" {
			return cfg, errors.New("set GOOGLE_CALENDAR_CLIENT_ID, GOOGLE_CALENDAR_CLIENT_SECRET, and GOOGLE_CALENDAR_REFRESH_TOKEN together")
		}
		cfg.calendar = &meet.Calendar{ID: env("GOOGLE_CALENDAR_ID", "primary"), ClientID: calendarClient,
			ClientSecret: calendarSecret, RefreshToken: calendarRefresh,
			HTTP: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}}}
	}

	jevKey := env("TYPESAFE_API_KEY", "")
	textURL, textModel, textKey := env("TEXT_API_BASE_URL", ""), env("TEXT_API_MODEL", ""), env("TEXT_API_KEY", "")
	if jevKey == "" && (textURL != "" || textModel != "" || textKey != "") {
		return cfg, errors.New("TYPESAFE_API_KEY is required when configuring the text provider")
	}
	if jevKey == "" {
		return cfg, nil
	}
	jevURL := env("TYPESAFE_API_URL", "https://api.typesafe.ai/v1/systemone")
	if err := validateURL(jevURL); err != nil {
		return cfg, fmt.Errorf("TYPESAFE_API_URL: %w", err)
	}
	if (textURL == "") != (textModel == "") || textURL == "" && textKey != "" {
		return cfg, errors.New("set TEXT_API_BASE_URL and TEXT_API_MODEL together")
	}
	if textURL != "" {
		if err := validateURL(textURL); err != nil {
			return cfg, fmt.Errorf("TEXT_API_BASE_URL: %w", err)
		}
		textURL = strings.TrimRight(textURL, "/") + "/chat/completions"
	}
	mode := env("TEXT_API_JSON_MODE", "json_schema")
	if mode != "json_schema" && mode != "json_object" {
		return cfg, errors.New("TEXT_API_JSON_MODE must be json_schema or json_object")
	}
	cfg.interpreter = &ai.Client{
		HTTP: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		JevURL: jevURL, JevKey: jevKey, JevModel: env("TYPESAFE_MODEL", "jev-latest"),
		TextURL: textURL, TextKey: textKey, TextModel: textModel, JSONMode: mode,
	}
	return cfg, nil
}

func validateURL(address string) error {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("expected an HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}
