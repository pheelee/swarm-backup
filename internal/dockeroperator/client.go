package dockeroperator

import (
	"context"
	"encoding/csv"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"

	dockercli "github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/flags"
	dockerclient "github.com/docker/docker/client"
)

// NewClient creates a Docker API client using Docker CLI host and context resolution.
func NewClient() (dockerclient.APIClient, error) {
	configFile := config.LoadDefaultConfigFile(io.Discard)
	resolved, err := dockercli.NewAPIClientFromFlags(&flags.ClientOptions{}, configFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resolved.Close() }()

	headers := maps.Clone(configFile.HTTPHeaders)
	if headers == nil {
		headers = make(map[string]string)
	}
	if value := os.Getenv("DOCKER_CUSTOM_HEADERS"); value != "" {
		fields, err := csv.NewReader(strings.NewReader(value)).Read()
		if err != nil {
			return nil, err
		}
		for _, field := range fields {
			key, value, _ := strings.Cut(field, "=")
			headers[http.CanonicalHeaderKey(strings.TrimSpace(key))] = value
		}
	}
	headers["User-Agent"] = dockercli.UserAgent()

	// CLI v29 uses a different SDK. Reuse its resolved SSH/TLS dialer while
	// retaining the API types used by the rest of the application.
	dial := resolved.Dialer()
	return dockerclient.NewClientWithOpts(
		dockerclient.WithHost(resolved.DaemonHost()),
		dockerclient.WithHTTPClient(&http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dial(ctx)
				},
			},
			CheckRedirect: dockerclient.CheckRedirect,
		}),
		dockerclient.WithScheme("http"),
		dockerclient.WithHTTPHeaders(headers),
		dockerclient.WithAPIVersionNegotiation(),
		dockerclient.WithVersionFromEnv(),
	)
}
