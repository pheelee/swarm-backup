package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
)

var envFileKeys = map[string]struct{}{
	"SB_REPOSITORY":              {},
	"SB_S3_REGION":               {},
	"SB_S3_BUCKET_LOOKUP":        {},
	"SB_VOLUME_ROOT":             {},
	"SB_LOCK_WAIT":               {},
	"SB_AUTO_INIT":               {},
	"SB_SCHEDULE":                {},
	"SB_PRUNE_SCHEDULE":          {},
	"SB_JITTER":                  {},
	"SB_DEFAULT_RETENTION":       {},
	"SB_STALE_AFTER":             {},
	"SB_SAFETY_KEEP":             {},
	"SB_CHECK_READ_DATA_SUBSETS": {},
	"SB_GRPC_LISTEN_ADDRESS":     {},
	"SB_MANAGER_GRPC_ADDR":       {},
	"SB_UI_LISTEN_ADDRESS":       {},
	"SB_CHECK_STATUS_FILE":       {},
	"SB_HEARTBEAT_FILE":          {},
	"SB_OIDC_ISSUER":             {},
	"SB_OIDC_CLIENT_ID":          {},
	"SB_OIDC_REDIRECT_URL":       {},
	"SB_OIDC_ROLE_CLAIM":         {},
	"SB_OIDC_ROLE_VIEWER":        {},
	"SB_OIDC_ROLE_OPERATOR":      {},
	"SB_OIDC_ROLE_ADMIN":         {},
}

func LoadEnvironmentFileFromEnv() error {
	path := strings.TrimSpace(os.Getenv("SB_CONFIG_FILE"))
	if path == "" {
		return nil
	}
	return LoadEnvironmentFile(path)
}

func LoadEnvironmentFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("configuration file path is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open configuration file: %w", err)
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	lineNumber := 0
	values := make(map[string]string)
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("configuration line %d must be KEY=value", lineNumber)
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if _, ok := envFileKeys[key]; !ok {
			return fmt.Errorf("configuration line %d contains unsupported key %q", lineNumber, key)
		}
		if _, ok := values[key]; ok {
			return fmt.Errorf("configuration key %q is repeated", key)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("configuration value for %q contains a control character", key)
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read configuration file: %w", err)
	}
	for key, value := range values {
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("set configuration value %q: %w", key, err)
			}
		}
	}
	return nil
}
