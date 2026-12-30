package grpcclient

import "context"

type bearerCredentials struct {
	token string
}

func (b bearerCredentials) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{
		"authorization": "Bearer " + b.token,
	}, nil
}

// RequireTransportSecurity returns false because transport encryption is
// provided by Docker Swarm's encrypted sb-control overlay network.
func (bearerCredentials) RequireTransportSecurity() bool {
	return false
}
