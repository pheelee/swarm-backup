package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvironmentFileAppliesValuesWithoutOverwritingEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.env")
	if err := os.WriteFile(path, []byte("# non-secret settings\nSB_S3_REGION=us-east-1\nSB_LOCK_WAIT=15m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SB_S3_REGION", "eu-west-1")
	if err := LoadEnvironmentFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("SB_S3_REGION"); got != "eu-west-1" {
		t.Fatalf("environment override = %q", got)
	}
	if got := os.Getenv("SB_LOCK_WAIT"); got != "15m" {
		t.Fatalf("file value = %q, want 15m", got)
	}
}

func TestLoadEnvironmentFileRejectsSecretsAndMalformedLines(t *testing.T) {
	for _, contents := range []string{
		"SB_S3_SECRET_KEY=not-allowed\n",
		"SB_OIDC_CLIENT_SECRET=not-allowed\n",
		"SB_MANAGER_TOKEN=not-allowed\n",
		"SB_S3_NETWORK=obsolete\n",
		"SB_JOB_IMAGE=obsolete\n",
		"SB_REPOSITORY\n",
		"SB_S3_REGION=one\nSB_S3_REGION=two\n",
		"SB_S3_REGION=bad\nvalue\n",
	} {
		path := filepath.Join(t.TempDir(), "backup.env")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := LoadEnvironmentFile(path); err == nil {
			t.Errorf("LoadEnvironmentFile accepted %q", contents)
		}
	}
}

func TestLoadEnvironmentFileAllowsNonSecretKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.env")
	contents := "SB_AUTO_INIT=true\nSB_GRPC_LISTEN_ADDRESS=:9090\nSB_MANAGER_GRPC_ADDR=sb-manager:9090\nSB_UI_LISTEN_ADDRESS=:8080\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"SB_AUTO_INIT", "SB_GRPC_LISTEN_ADDRESS", "SB_MANAGER_GRPC_ADDR", "SB_UI_LISTEN_ADDRESS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := LoadEnvironmentFile(path); err != nil {
		t.Fatalf("LoadEnvironmentFile failed: %v", err)
	}
	if got := os.Getenv("SB_MANAGER_GRPC_ADDR"); got != "sb-manager:9090" {
		t.Fatalf("SB_MANAGER_GRPC_ADDR = %q, want sb-manager:9090", got)
	}
}

func TestLoadEnvironmentFileFromEnvIsOptional(t *testing.T) {
	t.Setenv("SB_CONFIG_FILE", "")
	if err := LoadEnvironmentFileFromEnv(); err != nil {
		t.Fatal(err)
	}
}
