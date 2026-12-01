// Package config loads Mail Studio runtime configuration from the environment.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	HTTPAddr      string
	DatabaseURL   string
	EncryptionKey string // standard base64 of exactly 32 bytes
	PublicURL     *url.URL
	SecureCookies bool
	SessionTTL    time.Duration

	// Bootstrap creates the first login when the users table is empty. It
	// never overwrites an existing user.
	BootstrapEmail    string
	BootstrapPassword string

	WorkerInterval time.Duration
	DisableWorker  bool
}

func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:          env("MAILSTUDIO_HTTP_ADDR", ":8095"),
		DatabaseURL:       strings.TrimSpace(os.Getenv("MAILSTUDIO_DATABASE_URL")),
		EncryptionKey:     strings.TrimSpace(os.Getenv("MAILSTUDIO_ENCRYPTION_KEY")),
		BootstrapEmail:    strings.ToLower(strings.TrimSpace(os.Getenv("MAILSTUDIO_BOOTSTRAP_EMAIL"))),
		BootstrapPassword: os.Getenv("MAILSTUDIO_BOOTSTRAP_PASSWORD"),
		SessionTTL:        12 * time.Hour,
		WorkerInterval:    3 * time.Second,
		DisableWorker:     envBool("MAILSTUDIO_DISABLE_WORKER", false),
	}
	var problems []string
	if cfg.DatabaseURL == "" {
		problems = append(problems, "MAILSTUDIO_DATABASE_URL is required")
	}
	if cfg.EncryptionKey == "" {
		problems = append(problems, "MAILSTUDIO_ENCRYPTION_KEY is required (base64 of 32 random bytes)")
	}
	publicURL := env("MAILSTUDIO_PUBLIC_URL", "http://localhost:8095")
	parsed, err := url.Parse(publicURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		problems = append(problems, "MAILSTUDIO_PUBLIC_URL must be an absolute URL")
	} else {
		cfg.PublicURL = parsed
		cfg.SecureCookies = parsed.Scheme == "https"
	}
	if raw := strings.TrimSpace(os.Getenv("MAILSTUDIO_SESSION_HOURS")); raw != "" {
		hours, convErr := strconv.Atoi(raw)
		if convErr != nil || hours < 1 || hours > 24*30 {
			problems = append(problems, "MAILSTUDIO_SESSION_HOURS must be between 1 and 720")
		} else {
			cfg.SessionTTL = time.Duration(hours) * time.Hour
		}
	}
	if cfg.BootstrapEmail != "" && len(cfg.BootstrapPassword) < 12 {
		problems = append(problems, "MAILSTUDIO_BOOTSTRAP_PASSWORD must be at least 12 characters")
	}
	if len(problems) > 0 {
		return Config{}, errors.New(strings.Join(problems, "; "))
	}
	return cfg, nil
}

// Origin returns scheme://host used for same-origin checks on unsafe requests.
func (c Config) Origin() string {
	if c.PublicURL == nil {
		return ""
	}
	return fmt.Sprintf("%s://%s", c.PublicURL.Scheme, c.PublicURL.Host)
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
