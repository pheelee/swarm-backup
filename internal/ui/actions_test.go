package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestActionCLIArgsAreFixedAndAllowlisted(t *testing.T) {
	tests := []struct {
		name    string
		action  string
		request ActionRequest
		want    []string
	}{
		{name: "backup", action: "backup", request: ActionRequest{Target: "volume:db", Node: "worker-1"}, want: []string{"backup", "now", "--target", "volume:db", "--node", "worker-1"}},
		{name: "restore", action: "restore", request: ActionRequest{Target: "volume:db", Node: "worker-1", Snapshot: "a1b2c3d4", Settings: ActionSettings{Overwrite: true, SafetyCopy: true}}, want: []string{"restore", "volume:db", "--node", "worker-1", "--snapshot", "a1b2c3d4", "--overwrite", "--safety-copy"}},
		{name: "relabel sorted", action: "relabel", request: ActionRequest{Target: "volume:db", Node: "worker-1", Settings: ActionSettings{Set: map[string]string{"backup.retention": "7/4", "backup.enable": "true"}, Unset: []string{"backup.exclude"}}}, want: []string{"relabel", "db", "--node", "worker-1", "--set", "backup.enable=true", "--set", "backup.retention=7/4", "--unset", "backup.exclude"}},
		{name: "forget", action: "forget", request: ActionRequest{Target: "volume:old"}, want: []string{"forget-target", "volume:old", "--yes"}},
		{name: "prune now", action: "prune", want: []string{"prune", "now"}},
		{name: "quiesce", action: "quiesce", request: ActionRequest{Target: "volume:db", Node: "worker-1", Settings: ActionSettings{Purpose: "restore"}}, want: []string{"quiesce", "volume:db", "--node", "worker-1", "--purpose", "restore"}},
		{name: "release", action: "release", request: ActionRequest{Settings: ActionSettings{Lease: "0123456789abcdef0123456789abcdef"}}, want: []string{"quiesce", "release", "0123456789abcdef0123456789abcdef"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := actionCLIArgs(test.action, test.request)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("args=%q want=%q", got, test.want)
			}
		})
	}
	for _, action := range []string{"shell", "--direct"} {
		if args, err := actionCLIArgs(action, ActionRequest{}); err == nil || args != nil {
			t.Fatalf("action %q unexpectedly produced CLI args %q, err=%v", action, args, err)
		}
	}
}

func TestLimitedActionOutputMarksTruncation(t *testing.T) {
	buffer := &limitedBuffer{limit: 4}
	if _, err := buffer.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); !strings.Contains(got, "abcd") || !strings.Contains(got, "OUTPUT TRUNCATED") {
		t.Fatalf("truncated output=%q", got)
	}
}

func TestCLIExecutorCancellationSendsSIGTERM(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "sb")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ntrap 'exit 0' TERM\nwhile :; do :; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	executor := &cliActionExecutor{binary: binary}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := executor.run(ctx, "ignored")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled action error=%v", err)
	}
}

func TestCLIExecutorDoesNotInheritOIDCClientSecret(t *testing.T) {
	t.Setenv("SB_OIDC_CLIENT_SECRET", "private-value")
	binary := filepath.Join(t.TempDir(), "sb")
	script := "#!/bin/sh\nif [ \"${SB_OIDC_CLIENT_SECRET+x}\" = x ]; then exit 7; fi\nprintf absent\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	executor := &cliActionExecutor{binary: binary}
	output, err := executor.run(context.Background(), "ignored")
	if err != nil || output != "absent" {
		t.Fatalf("output=%q err=%v", output, err)
	}
}

func TestActionRoleMatrix(t *testing.T) {
	for action, role := range supportedUIActions {
		if roleAllowed(Viewer, role) {
			t.Errorf("Viewer was granted %s", action)
		}
		expectedOperator := role == Operator
		if roleAllowed(Operator, role) != expectedOperator {
			t.Errorf("Operator permission for %s=%t, want %t", action, roleAllowed(Operator, role), expectedOperator)
		}
		if !roleAllowed(Admin, role) {
			t.Errorf("Admin was denied %s", action)
		}
	}
}

func TestActionOutputRedactsCredentialsAndRepositoryURLs(t *testing.T) {
	t.Setenv("SB_OIDC_CLIENT_SECRET", "oidc-private-value")
	err := errors.New("failed password=plain oidc-private-value s3://private-bucket/object https://user:pass@example.invalid/path")
	got := redactActionError(err)
	for _, forbidden := range []string{"plain", "oidc-private-value", "s3://", "https://", "private-bucket", "user:pass"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("redaction retained %q in %q", forbidden, got)
		}
	}
}

func TestActionOutputRedactsConfiguredOIDCSecretFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oidc-secret")
	if err := os.WriteFile(path, []byte("custom-oidc-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SB_OIDC_CLIENT_SECRET_FILE", path)
	got := redactActionError(errors.New("unexpected custom-oidc-secret in output"))
	if strings.Contains(got, "custom-oidc-secret") {
		t.Fatalf("redaction retained OIDC secret: %q", got)
	}
}

func TestActionRequestRejectsUnsafeOrIrrelevantSettings(t *testing.T) {
	tests := []struct {
		name    string
		action  string
		request ActionRequest
	}{
		{name: "backup with extra force", action: "backup", request: ActionRequest{Target: "volume:db", Node: "node-a", Settings: ActionSettings{Force: true}}},
		{name: "relabel non-volume", action: "relabel", request: ActionRequest{Target: "path:/tmp/data", Node: "node-a", Settings: ActionSettings{Set: map[string]string{"backup.retention": "7/4"}}}},
		{name: "relabel newline", action: "relabel", request: ActionRequest{Target: "volume:db", Node: "node-a", Settings: ActionSettings{Set: map[string]string{"backup.retention": "7/4\n--force"}}}},
		{name: "safety copy without overwrite", action: "restore", request: ActionRequest{Target: "volume:db", Node: "node-a", Snapshot: "a1b2c3d4", Settings: ActionSettings{SafetyCopy: true}}},
		{name: "quiesce purpose missing", action: "quiesce", request: ActionRequest{Target: "volume:db", Node: "node-a"}},
		{name: "release invalid lease", action: "release", request: ActionRequest{Settings: ActionSettings{Lease: "../../release"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := validateActionRequest(test.action, test.request); err == nil {
				t.Fatal("unsafe or irrelevant request was accepted")
			}
		})
	}
}
