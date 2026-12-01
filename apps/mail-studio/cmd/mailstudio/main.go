// Command mailstudio runs the Mail Studio web app and campaign worker.
//
//	mailstudio [serve]              start the web server and send worker
//	mailstudio set-password EMAIL   create or reset a login (password read from stdin)
//	mailstudio healthcheck          probe the local /healthz endpoint (for Docker)
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/config"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/vault"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/web"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(log)
	case "set-password":
		if len(os.Args) != 3 {
			err = errors.New("usage: mailstudio set-password EMAIL  (password on stdin)")
			break
		}
		err = setPassword(os.Args[2])
	case "healthcheck":
		err = healthcheck()
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mailstudio:", err)
		os.Exit(1)
	}
}

func serve(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	v, err := vault.New(cfg.EncryptionKey)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := connectWithRetry(ctx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	version, _ := st.SchemaVersion(ctx)
	if err := bootstrapUser(ctx, st, cfg, log); err != nil {
		return err
	}

	mail := mailer.New(nil)
	srv, err := web.New(cfg, st, v, mail, log)
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       90 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	workerDone := make(chan struct{})
	if !cfg.DisableWorker {
		worker := &campaign.Worker{Store: st, Vault: v, Mail: mail, Interval: cfg.WorkerInterval, Log: log.With("component", "worker")}
		go func() {
			defer close(workerDone)
			worker.Run(ctx)
		}()
	} else {
		close(workerDone)
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("mail studio listening", "addr", cfg.HTTPAddr, "schema", version, "worker", !cfg.DisableWorker)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	select {
	case <-workerDone:
	case <-shutdownCtx.Done():
	}
	return nil
}

func connectWithRetry(ctx context.Context, url string, log *slog.Logger) (*store.Store, error) {
	var lastErr error
	for attempt := 1; attempt <= 30; attempt++ {
		st, err := store.Open(ctx, url)
		if err == nil {
			return st, nil
		}
		lastErr = err
		log.Warn("database not ready", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, lastErr
}

// bootstrapUser creates the first login from the environment when no users exist.
func bootstrapUser(ctx context.Context, st *store.Store, cfg config.Config, log *slog.Logger) error {
	n, err := st.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if cfg.BootstrapEmail == "" {
		log.Warn("no users exist; set MAILSTUDIO_BOOTSTRAP_EMAIL/PASSWORD or run `mailstudio set-password`")
		return nil
	}
	hash, err := web.HashPassword(cfg.BootstrapPassword)
	if err != nil {
		return err
	}
	if _, err := st.CreateUser(ctx, cfg.BootstrapEmail, "Administrator", hash); err != nil && !errors.Is(err, store.ErrDuplicate) {
		return err
	}
	log.Info("created bootstrap login")
	return nil
}

func setPassword(email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") {
		return errors.New("a valid email is required")
	}
	databaseURL := strings.TrimSpace(os.Getenv("MAILSTUDIO_DATABASE_URL"))
	if databaseURL == "" {
		return errors.New("MAILSTUDIO_DATABASE_URL is required")
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return errors.New("provide the new password on stdin")
	}
	password := strings.TrimRight(line, "\r\n")
	if err := web.ValidatePassword(password); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	hash, err := web.HashPassword(password)
	if err != nil {
		return err
	}
	user, err := st.UserByEmail(ctx, email)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if _, err := st.CreateUser(ctx, email, "", hash); err != nil {
			return err
		}
		fmt.Println("created login for", email)
	case err != nil:
		return err
	default:
		if err := st.SetPassword(ctx, user.ID, hash, nil); err != nil {
			return err
		}
		fmt.Println("password updated for", email, "(all sessions signed out)")
	}
	return nil
}

func healthcheck() error {
	addr := strings.TrimSpace(os.Getenv("MAILSTUDIO_HTTP_ADDR"))
	if addr == "" {
		addr = ":8095"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %d", resp.StatusCode)
	}
	return nil
}
