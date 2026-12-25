package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration. Nothing business-critical is hardcoded
// in services or handlers; tests construct Config directly.
type Config struct {
	DatabaseURL string
	APIAddr     string
	AIBaseURL   string
	ShopBaseURL string

	AITimeout        time.Duration
	ShopTimeout      time.Duration
	LedgerTimeout    time.Duration
	AIMaxConcurrency int
	AIMaxRetries     int

	// PolicyNow is the fixed evaluation clock supplied by inbox.json. Using it
	// instead of time.Now() makes the supplied dataset deterministic.
	PolicyNow time.Time

	InboxPath string
	LogLevel  string
}

// Load reads configuration from the environment with assessment-safe defaults.
func Load() (Config, error) {
	nowStr := get("POLICY_NOW", "2026-12-20T10:10:00")
	now, err := parseTime(nowStr)
	if err != nil {
		return Config{}, fmt.Errorf("POLICY_NOW: %w", err)
	}

	cfg := Config{
		DatabaseURL:      get("DATABASE_URL", "postgres://deskpilot:deskpilot@127.0.0.1:5432/deskpilot?sslmode=disable"),
		APIAddr:          get("API_ADDR", ":8080"),
		AIBaseURL:        strings.TrimRight(get("AI_BASE_URL", "http://127.0.0.1:9090"), "/"),
		ShopBaseURL:      strings.TrimRight(get("SHOP_BASE_URL", "http://127.0.0.1:9090"), "/"),
		AITimeout:        getDuration("AI_TIMEOUT", 3*time.Second),
		ShopTimeout:      getDuration("SHOP_TIMEOUT", 4*time.Second),
		LedgerTimeout:    getDuration("LEDGER_TIMEOUT", 3*time.Second),
		AIMaxConcurrency: getInt("AI_MAX_CONCURRENCY", 5),
		AIMaxRetries:     getInt("AI_MAX_RETRIES", 2),
		PolicyNow:        now,
		InboxPath:        get("INBOX_PATH", "../DeskPilot_Starter_Kit/inbox.json"),
		LogLevel:         get("LOG_LEVEL", "info"),
	}
	if cfg.AIMaxConcurrency < 1 || cfg.AIMaxConcurrency > 5 {
		return Config{}, fmt.Errorf("AI_MAX_CONCURRENCY must be between 1 and 5 (hard assessment cap)")
	}
	if cfg.AIMaxRetries < 0 || cfg.AIMaxRetries > 5 {
		return Config{}, fmt.Errorf("AI_MAX_RETRIES must be between 0 and 5")
	}
	if cfg.AITimeout <= 0 || cfg.ShopTimeout <= 0 || cfg.LedgerTimeout <= 0 {
		return Config{}, fmt.Errorf("timeouts must be positive")
	}
	return cfg, nil
}

func get(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func getDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

func getInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// parseTime supports both the inbox's naive local timestamp and RFC3339.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05", s)
}
