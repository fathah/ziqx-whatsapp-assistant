package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"

	"ziqx/whatsapp-assistant/internal/admin"
	"ziqx/whatsapp-assistant/internal/ai"
	"ziqx/whatsapp-assistant/internal/auth"
	"ziqx/whatsapp-assistant/internal/group"
	"ziqx/whatsapp-assistant/internal/sqlite"
	"ziqx/whatsapp-assistant/internal/wa"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := healthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: assistant [healthcheck]")
		os.Exit(2)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, log); err != nil {
		log.Error("service stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	lock, err := sqlite.Lock(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("open data directory or acquire single-instance lock: %w", err)
	}
	defer lock.Close()

	adminDB, err := sqlite.Open(ctx, filepath.Join(cfg.dataDir, "admin.db"), admin.Schema)
	if err != nil {
		return fmt.Errorf("open admin database: %w", err)
	}
	defer adminDB.Close()
	groupDB, err := group.OpenDatabase(ctx, filepath.Join(cfg.dataDir, "assistant.db"))
	if err != nil {
		return fmt.Errorf("open assistant database: %w", err)
	}
	defer groupDB.Close()

	transport := wa.New(filepath.Join(cfg.dataDir, "whatsapp.db"), cfg.wakeWord, log)
	assistant := &group.Service{DB: groupDB, Sender: transport,
		Log: log, Location: cfg.location, WakeWord: cfg.wakeWord, VerificationPhone: cfg.authPhone,
		LookupAlternateJID: transport.LookupAlternateJID}
	if cfg.interpreter != nil {
		cfg.interpreter.Prompts = &ai.PromptStore{DB: adminDB}
		assistant.AI = cfg.interpreter
	}
	if cfg.calendar != nil {
		assistant.Calendar = cfg.calendar
	}
	panel := &admin.Service{DB: adminDB, Group: assistant, WhatsApp: transport, AuthEnabled: cfg.authEnabled,
		Log: log, Password: cfg.adminPassword, Secure: !cfg.adminInsecure, Location: cfg.location,
		ReminderCron: cfg.reminderCron, CleanupCron: cfg.cleanupCron,
		SendTestPoll: func(ctx context.Context) error { return assistant.SendTestFoodPoll(ctx, transport) }}

	type endpoint struct {
		name string
		http *http.Server
	}
	servers := []endpoint{{"admin", newServer(cfg.adminAddr, panel.Handler())}}
	cleanup := panel.Cleanup
	if cfg.authEnabled {
		authDB, err := sqlite.Open(ctx, filepath.Join(cfg.dataDir, "auth.db"), auth.Schema)
		if err != nil {
			return fmt.Errorf("open verification database: %w", err)
		}
		defer authDB.Close()
		verification := &auth.Service{DB: authDB, Log: log, APIToken: cfg.authAPIKey, Phone: cfg.authPhone,
			PhoneID: cfg.phoneID, BusinessID: cfg.businessID, AppSecret: cfg.appSecret, WebhookToken: cfg.webhookToken,
			Keyword: cfg.authKeyword}
		api, webhook := http.NewServeMux(), http.NewServeMux()
		verification.RegisterAPI(api)
		verification.RegisterWebhook(webhook)
		api.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		servers = append(servers, endpoint{"verification API", newServer(cfg.apiAddr, api)}, endpoint{"Meta webhook", newServer(cfg.webhookAddr, webhook)})
		cleanup = func(ctx context.Context) error {
			return errors.Join(panel.Cleanup(ctx), verification.Cleanup(ctx))
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	scheduler := cron.New(cron.WithLocation(cfg.location), cron.WithChain(cron.SkipIfStillRunning(cron.DiscardLogger)))
	if _, err := scheduler.AddFunc(cfg.reminderCron, func() {
		if !transport.Ready() {
			panel.RecordJob(ctx, "Reminders", "WhatsApp offline")
			return
		}
		jobCtx, done := context.WithTimeout(ctx, 2*time.Minute)
		defer done()
		jobResult(ctx, panel, log, "Reminders", assistant.Reminders(jobCtx))
	}); err != nil {
		return fmt.Errorf("REMINDER_CRON: %w", err)
	}
	if _, err := scheduler.AddFunc("* * * * *", func() {
		jobCtx, done := context.WithTimeout(ctx, 30*time.Second)
		defer done()
		if err := assistant.FoodPolls(jobCtx, transport, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn("food poll job failed", "error", err)
		}
	}); err != nil {
		return fmt.Errorf("schedule food polls: %w", err)
	}
	if _, err := scheduler.AddFunc(cfg.cleanupCron, func() {
		jobCtx, done := context.WithTimeout(ctx, time.Minute)
		defer done()
		jobResult(ctx, panel, log, "Cleanup", errors.Join(cleanup(jobCtx), assistant.CleanupAuthReplies(jobCtx)))
	}); err != nil {
		return fmt.Errorf("CLEANUP_CRON: %w", err)
	}

	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.http.Addr)
		if err != nil {
			return fmt.Errorf("listen for %s: %w", server.name, err)
		}
		defer listener.Close()
		listeners = append(listeners, listener)
	}

	errs := make(chan error, len(servers))
	for index, server := range servers {
		go func(listener net.Listener) {
			log.Info("HTTP listener started", "service", server.name, "address", listener.Addr())
			if err := server.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("%s: %w", server.name, err)
			}
		}(listeners[index])
	}

	var workers sync.WaitGroup
	workers.Go(func() { assistant.Run(ctx) })
	workers.Go(func() { transport.Run(ctx, assistant, cfg.authCallback) })
	scheduler.Start()

	var result error
	select {
	case <-ctx.Done():
	case result = <-errs:
	}
	cancel()
	stopped := scheduler.Stop()
	drain, done := context.WithTimeout(context.Background(), 12*time.Second)
	defer done()
	var shutdown sync.WaitGroup
	for _, server := range servers {
		shutdown.Go(func() {
			if err := server.http.Shutdown(drain); err != nil {
				server.http.Close()
			}
		})
	}
	shutdown.Wait()
	workers.Wait()
	<-stopped.Done()
	return result
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 12 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10}
}

func jobResult(ctx context.Context, panel *admin.Service, log *slog.Logger, name string, err error) {
	if ctx.Err() != nil {
		return
	}
	outcome := "OK"
	if err != nil {
		outcome = "Error"
		log.Warn("scheduled job failed", "job", name, "error", err)
	}
	panel.RecordJob(ctx, name, outcome)
}

func healthcheck() error {
	addr := env("ADMIN_LISTEN", "127.0.0.1:8080")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	} else if host == "::" {
		host = "::1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned %d", resp.StatusCode)
	}
	return nil
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func boolEnv(key string) (bool, error) {
	raw := env(key, "false")
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return value, nil
}

var _ group.Interpreter = (*ai.Client)(nil)
