package ui

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveOIDCClientSecret(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		hasValue bool
		path     string
		fileData string
		fileErr  error
		want     string
		wantPath string
		wantErr  string
	}{
		{name: "environment", value: "  example secret  ", hasValue: true, want: "  example secret  "},
		{name: "default file", fileData: "file-secret\n", want: "file-secret", wantPath: "/run/secrets/sb_oidc_client_secret"},
		{name: "configured file", path: "/test/secret", fileData: "file-secret\r\n", want: "file-secret", wantPath: "/test/secret"},
		{name: "empty environment", hasValue: true, wantErr: "OIDC client secret is empty"},
		{name: "empty file", fileData: "\n", wantPath: "/run/secrets/sb_oidc_client_secret", wantErr: "OIDC client secret is empty"},
		{name: "file read failure", path: "/test/secret", fileErr: errors.New("sensitive error"), wantPath: "/test/secret", wantErr: "read OIDC client secret from configured secret file"},
		{name: "conflicting sources", value: "private-value", hasValue: true, path: "/test/secret", wantErr: "set only one of SB_OIDC_CLIENT_SECRET and SB_OIDC_CLIENT_SECRET_FILE"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calledPath := ""
			readFile := func(path string) ([]byte, error) {
				calledPath = path
				return []byte(test.fileData), test.fileErr
			}
			got, err := resolveOIDCClientSecret(test.value, test.hasValue, test.path, readFile)
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("error=%v, want %q", err, test.wantErr)
				}
				if strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "sensitive error") {
					t.Fatalf("error leaked sensitive data: %v", err)
				}
			} else if err != nil || got != test.want {
				t.Fatalf("secret=%q err=%v", got, err)
			}
			if calledPath != test.wantPath {
				t.Fatalf("read path=%q, want %q", calledPath, test.wantPath)
			}
		})
	}
}
