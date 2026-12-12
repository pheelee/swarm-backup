package dockeroperator

import (
	"io"

	dockercli "github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/flags"
	dockerclient "github.com/docker/docker/client"
)

// NewClient creates a Docker API client using Docker CLI host and context resolution.
func NewClient() (dockerclient.APIClient, error) {
	configFile := config.LoadDefaultConfigFile(io.Discard)
	client, err := dockercli.NewAPIClientFromFlags(&flags.ClientOptions{}, configFile)
	if err != nil {
		return nil, err
	}
	return client, nil
}
