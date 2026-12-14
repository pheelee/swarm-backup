package dockeroperator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/cli/cli/config"
	dockerclient "github.com/docker/docker/client"
)

func TestNewClientPreservesTransportHeadersAndVersionNegotiation(t *testing.T) {
	for _, test := range []struct {
		name       string
		tls        bool
		apiVersion string
	}{
		{name: "tcp"},
		{name: "tls-context", tls: true},
		{name: "explicit-api-version", apiVersion: "1.46"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := t.TempDir()
			config.SetDir(configDir)
			t.Setenv("DOCKER_CONFIG", configDir)
			t.Setenv("DOCKER_CONTEXT", "")
			t.Setenv("DOCKER_API_VERSION", test.apiVersion)
			t.Setenv("DOCKER_CUSTOM_HEADERS", "X-Override=environment,X-Extra=extra")
			versionPath := "/v1.47/version"
			if test.apiVersion != "" {
				versionPath = "/v" + test.apiVersion + "/version"
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Config") != "config" || r.Header.Get("X-Override") != "environment" ||
					r.Header.Get("X-Extra") != "extra" {
					t.Errorf("Docker request lost custom headers: %v", r.Header)
				}
				switch r.URL.Path {
				case "/_ping":
					if test.apiVersion != "" {
						t.Error("explicit API version unexpectedly triggered negotiation")
					}
					w.Header().Set("API-Version", "1.47")
				case versionPath:
					_, _ = w.Write([]byte(`{"Version":"test-daemon","ApiVersion":"1.47"}`))
				default:
					t.Errorf("unexpected Docker API path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			var server *httptest.Server
			if test.tls {
				server = httptest.NewTLSServer(handler)
			} else {
				server = httptest.NewServer(handler)
			}
			defer server.Close()
			host := "tcp://" + strings.TrimPrefix(strings.TrimPrefix(server.URL, "https://"), "http://")
			currentContext := "default"
			if test.tls {
				currentContext = "tls-manager"
				t.Setenv("DOCKER_HOST", "")
				contextID := sha256.Sum256([]byte(currentContext))
				id := hex.EncodeToString(contextID[:])
				metaDir := filepath.Join(configDir, "contexts", "meta", id)
				tlsDir := filepath.Join(configDir, "contexts", "tls", id, "docker")
				for _, dir := range []string{metaDir, tlsDir} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				metadata, err := json.Marshal(map[string]any{
					"Name": currentContext,
					"Endpoints": map[string]any{"docker": map[string]any{
						"Host": host, "SkipTLSVerify": false,
					}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(metaDir, "meta.json"), metadata, 0o600); err != nil {
					t.Fatal(err)
				}
				cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
				if err := os.WriteFile(filepath.Join(tlsDir, "ca.pem"), cert, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("DOCKER_HOST", host)
			}
			configuration, err := json.Marshal(map[string]any{
				"currentContext": currentContext,
				"HttpHeaders":    map[string]string{"X-Config": "config", "X-Override": "configuration"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(configDir, "config.json"), configuration, 0o600); err != nil {
				t.Fatal(err)
			}
			client, err := NewClient()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			version, err := client.ServerVersion(context.Background())
			if err != nil || version.Version != "test-daemon" {
				t.Fatalf("ServerVersion() = %+v, %v", version, err)
			}
		})
	}
}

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
