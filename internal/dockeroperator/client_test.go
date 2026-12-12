package dockeroperator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/cli/cli/config"
	dockerclient "github.com/docker/docker/client"
)

func TestNewClientUsesDockerContext(t *testing.T) {
	configDir := t.TempDir()
	config.SetDir(configDir)
	t.Setenv("DOCKER_CONFIG", configDir)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")

	const contextName = "swarm-manager"
	const endpoint = "tcp://manager.example.test:2376"
	config, err := json.Marshal(map[string]string{"currentContext": contextName})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}

	contextID := sha256.Sum256([]byte(contextName))
	contextDir := filepath.Join(configDir, "contexts", "meta", hex.EncodeToString(contextID[:]))
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]any{
		"Name": contextName,
		"Endpoints": map[string]any{
			"docker": map[string]any{"Host": endpoint, "SkipTLSVerify": false},
		},
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "meta.json"), metadataJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	api, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	client, ok := api.(*dockerclient.Client)
	if !ok {
		t.Fatalf("Docker API client has unexpected type %T", api)
	}
	if got := client.DaemonHost(); got != endpoint {
		t.Fatalf("Docker host = %q, want %q", got, endpoint)
	}
}

func TestNewClientUsesSSHContextEndpoint(t *testing.T) {
	configDir := t.TempDir()
	config.SetDir(configDir)
	t.Setenv("DOCKER_CONFIG", configDir)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "remote")

	contextID := sha256.Sum256([]byte("remote"))
	contextDir := filepath.Join(configDir, "contexts", "meta", hex.EncodeToString(contextID[:]))
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]any{
		"Name": "remote",
		"Endpoints": map[string]any{
			"docker": map[string]any{"Host": "ssh://backup@example.test", "SkipTLSVerify": false},
		},
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "meta.json"), metadataJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	api, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	client, ok := api.(*dockerclient.Client)
	if !ok {
		t.Fatalf("Docker API client has unexpected type %T", api)
	}
	if got, want := client.DaemonHost(), "http://docker.example.com"; got != want {
		t.Fatalf("Docker host = %q, want %q", got, want)
	}
}

func TestNewClientUsesDockerHostOverride(t *testing.T) {
	configDir := t.TempDir()
	config.SetDir(configDir)
	t.Setenv("DOCKER_CONFIG", configDir)
	t.Setenv("DOCKER_HOST", "tcp://override.example.test:2376")
	t.Setenv("DOCKER_CONTEXT", "missing-context")

	api, err := NewClient()
	if err != nil {
		t.Fatal(err)
	}
	client, ok := api.(*dockerclient.Client)
	if !ok {
		t.Fatalf("Docker API client has unexpected type %T", api)
	}
	if got, want := client.DaemonHost(), "tcp://override.example.test:2376"; got != want {
		t.Fatalf("Docker host = %q, want %q", got, want)
	}
}
