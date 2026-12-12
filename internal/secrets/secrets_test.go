package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAndRedact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Load(map[string]string{"repo": path})
	if err != nil {
		t.Fatal(err)
	}
	value, err := store.Get("repo")
	if err != nil || value != "secret-value" {
		t.Fatalf("Get() = %q, %v", value, err)
	}
	if got := store.Redact("credential=secret-value"); got != "credential=[REDACTED]" {
		t.Fatalf("Redact() = %q", got)
	}
}

func TestLoadRejectsMissingAndEmptySecrets(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(t.TempDir(), "missing"), empty} {
		if _, err := Load(map[string]string{"repo": path}); err == nil {
			t.Errorf("Load(%q) returned no error", path)
		}
	}
}

func TestRedactErrorPreservesCauseWithoutExposingSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("token-123"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Load(map[string]string{"token": path})
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("request failed with token-123")
	got := store.RedactError(cause)
	if errors.Is(got, cause) == false {
		t.Fatal("redacted error does not preserve its cause")
	}
	if strings.Contains(got.Error(), "token-123") || !strings.Contains(got.Error(), "[REDACTED]") {
		t.Fatalf("RedactError() exposed the secret: %q", got)
	}
}
