package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	defaultVolumeRoot    = "/var/lib/docker/volumes"
	defaultLockWait      = 30 * time.Minute
	defaultSchedule      = "0 2 * * *"
	defaultPruneSchedule = "0 5 * * *"
	defaultJitter        = time.Hour
	defaultRetention     = "7/4"
	defaultStaleAfter    = 36 * time.Hour
	defaultManagerURL    = "http://sb-manager:8080"
	defaultSafetyKeep    = 30 * 24 * time.Hour
	defaultDataChecks    = 30
)

type Retention struct {
	Daily  int
	Weekly int
}

func durationOrDaysValue(values map[string]string, key string, fallback time.Duration) (time.Duration, error) {
	value, ok := values[key]
	if !ok {
		return fallback, nil
	}
	if strings.HasSuffix(value, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(value, "d"))
		if err != nil || days <= 0 || strconv.Itoa(days)+"d" != value ||
			int64(days) > int64((1<<63-1)/int64(24*time.Hour)) {
			return 0, fmt.Errorf("%s must be a positive duration such as 30d", key)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 30d", key)
	}
	return duration, nil
}

func positiveIntValue(values map[string]string, key string, fallback int) (int, error) {
	value, ok := values[key]
	if !ok {
		return fallback, nil
	}
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 || strconv.Itoa(number) != value {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return number, nil
}

func (r Retention) String() string {
	return fmt.Sprintf("%d/%d", r.Daily, r.Weekly)
}

type Config struct {
	Repository       string
	S3Region         string
	S3BucketLookup   string
	S3Network        string
	VolumeRoot       string
	LockWait         time.Duration
	Schedule         string
	PruneSchedule    string
	Jitter           time.Duration
	DefaultRetention Retention
	StaleAfter       time.Duration
	SafetyKeep       time.Duration
	CheckDataSubsets int
	ManagerURL       string
}

func FromEnv() (Config, error) {
	names := []string{
		"SB_REPOSITORY",
		"SB_S3_REGION",
		"SB_S3_BUCKET_LOOKUP",
		"SB_S3_NETWORK",
		"SB_VOLUME_ROOT",
		"SB_LOCK_WAIT",
		"SB_SCHEDULE",
		"SB_PRUNE_SCHEDULE",
		"SB_JITTER",
		"SB_DEFAULT_RETENTION",
		"SB_STALE_AFTER",
		"SB_SAFETY_KEEP",
		"SB_CHECK_READ_DATA_SUBSETS",
		"SB_MANAGER_URL",
	}
	values := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
	}
	return Parse(values)
}

func Parse(values map[string]string) (Config, error) {
	retentionText := valueOr(values, "SB_DEFAULT_RETENTION", defaultRetention)
	retention, err := ParseRetention(retentionText)
	if err != nil {
		return Config{}, fmt.Errorf("SB_DEFAULT_RETENTION: %w", err)
	}

	cfg := Config{
		Repository:       values["SB_REPOSITORY"],
		S3Region:         values["SB_S3_REGION"],
		S3BucketLookup:   values["SB_S3_BUCKET_LOOKUP"],
		S3Network:        values["SB_S3_NETWORK"],
		VolumeRoot:       valueOr(values, "SB_VOLUME_ROOT", defaultVolumeRoot),
		Schedule:         valueOr(values, "SB_SCHEDULE", defaultSchedule),
		PruneSchedule:    valueOr(values, "SB_PRUNE_SCHEDULE", defaultPruneSchedule),
		DefaultRetention: retention,
		ManagerURL:       valueOr(values, "SB_MANAGER_URL", defaultManagerURL),
	}
	if cfg.LockWait, err = durationValue(values, "SB_LOCK_WAIT", defaultLockWait); err != nil {
		return Config{}, err
	}
	if cfg.Jitter, err = durationValue(values, "SB_JITTER", defaultJitter); err != nil {
		return Config{}, err
	}
	if cfg.StaleAfter, err = durationValue(values, "SB_STALE_AFTER", defaultStaleAfter); err != nil {
		return Config{}, err
	}
	if cfg.SafetyKeep, err = durationOrDaysValue(values, "SB_SAFETY_KEEP", defaultSafetyKeep); err != nil {
		return Config{}, err
	}
	if cfg.CheckDataSubsets, err = positiveIntValue(values, "SB_CHECK_READ_DATA_SUBSETS", defaultDataChecks); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if !filepath.IsAbs(c.VolumeRoot) {
		return errors.New("SB_VOLUME_ROOT must be an absolute path")
	}
	if c.LockWait <= 0 {
		return errors.New("SB_LOCK_WAIT must be positive")
	}
	if c.Jitter < 0 {
		return errors.New("SB_JITTER must not be negative")
	}
	if c.StaleAfter <= 0 {
		return errors.New("SB_STALE_AFTER must be positive")
	}
	if c.SafetyKeep <= 0 {
		return errors.New("SB_SAFETY_KEEP must be positive")
	}
	if c.CheckDataSubsets <= 0 {
		return errors.New("SB_CHECK_READ_DATA_SUBSETS must be positive")
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	if _, err := parser.Parse(c.Schedule); err != nil {
		return fmt.Errorf("SB_SCHEDULE is invalid: %w", err)
	}
	if _, err := parser.Parse(c.PruneSchedule); err != nil {
		return fmt.Errorf("SB_PRUNE_SCHEDULE is invalid: %w", err)
	}
	if c.S3BucketLookup != "" {
		switch c.S3BucketLookup {
		case "auto", "path", "dns":
		default:
			return fmt.Errorf("SB_S3_BUCKET_LOOKUP must be auto, path, or dns")
		}
	}
	if err := ValidateManagerURL(c.ManagerURL); err != nil {
		return err
	}
	if strings.ContainsAny(c.Repository, "\r\n") {
		return errors.New("SB_REPOSITORY must not contain a line break")
	}
	return nil
}

func ValidateManagerURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return errors.New("manager URL must be an http or https base URL without user info, path, query or fragment")
	}
	return nil
}

func (c Config) RequireRepository() error {
	if strings.TrimSpace(c.Repository) == "" {
		return errors.New("SB_REPOSITORY is required")
	}
	return nil
}

func ParseRetention(value string) (Retention, error) {
	parts := strings.Split(value, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Retention{}, errors.New("retention must have the form <daily>/<weekly>")
	}
	daily, err := strconv.Atoi(parts[0])
	if err != nil || daily < 0 || strconv.Itoa(daily) != parts[0] {
		return Retention{}, errors.New("daily retention must be a non-negative integer")
	}
	weekly, err := strconv.Atoi(parts[1])
	if err != nil || weekly < 0 || strconv.Itoa(weekly) != parts[1] {
		return Retention{}, errors.New("weekly retention must be a non-negative integer")
	}
	return Retention{Daily: daily, Weekly: weekly}, nil
}

func valueOr(values map[string]string, key, fallback string) string {
	if value, ok := values[key]; ok {
		return value
	}
	return fallback
}

func durationValue(values map[string]string, key string, fallback time.Duration) (time.Duration, error) {
	value, ok := values[key]
	if !ok {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 && key != "SB_JITTER" {
		return 0, fmt.Errorf("%s must be a valid positive duration", key)
	}
	if key == "SB_JITTER" && duration < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	return duration, nil
}
