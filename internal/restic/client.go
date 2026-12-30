package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/resilience"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

type Config struct {
	Binary          string
	Repository      string
	PasswordFile    string
	AccessKeyID     string
	SecretAccessKey string
	Region          string
	BucketLookup    string
	LockWait        time.Duration
	Timeout         time.Duration
	Redactions      []string
	BaseEnvironment []string
}

type Result struct {
	Stdout []byte
	Stderr []byte
}

type Client struct {
	config Config
}

func New(config Config) (*Client, error) {
	if config.Binary == "" {
		config.Binary = "restic"
	}
	if config.Repository == "" || strings.ContainsAny(config.Repository, "\r\n") {
		return nil, errors.New("restic repository is required and must be a single line")
	}
	if config.PasswordFile == "" {
		return nil, errors.New("restic password file is required")
	}
	if config.AccessKeyID == "" || config.SecretAccessKey == "" {
		return nil, errors.New("S3 access and secret keys are required")
	}
	if config.LockWait <= 0 {
		return nil, errors.New("restic lock wait must be positive")
	}
	if config.Timeout <= 0 {
		return nil, errors.New("restic timeout must be positive")
	}
	if config.BucketLookup != "" && config.BucketLookup != "auto" &&
		config.BucketLookup != "path" && config.BucketLookup != "dns" {
		return nil, errors.New("S3 bucket lookup must be auto, path, or dns")
	}
	if strings.ContainsAny(config.Region, "\r\n") {
		return nil, errors.New("S3 region must be a single line")
	}
	return &Client{config: config}, nil
}

func (c *Client) Arguments(command string, args ...string) ([]string, error) {
	if c == nil {
		return nil, errors.New("restic client is nil")
	}
	if command == "" || strings.HasPrefix(command, "-") || strings.ContainsAny(command, " \t\r\n") {
		return nil, errors.New("restic command must be a single command name")
	}
	result := []string{"-r", c.config.Repository}
	if c.config.Region != "" {
		result = append(result, "-o", "s3.region="+c.config.Region)
	}
	if c.config.BucketLookup != "" {
		result = append(result, "-o", "s3.bucket-lookup="+c.config.BucketLookup)
	}
	result = append(result, "--retry-lock", c.config.LockWait.String(), command)
	result = append(result, args...)
	if err := c.rejectSecretArguments(result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Client) rejectSecretArguments(args []string) error {
	secrets := append(append([]string(nil), c.config.Redactions...), c.config.AccessKeyID, c.config.SecretAccessKey)
	for _, arg := range args {
		values := []string{arg}
		if encoded, ok := strings.CutPrefix(arg, "labels="); ok {
			labels, err := snapshot.DecodeLabels(encoded)
			if err == nil {
				for key, value := range labels {
					values = append(values, key, value)
				}
			}
		}
		for _, value := range values {
			for _, secret := range secrets {
				if secret != "" && strings.Contains(value, secret) {
					return errors.New("restic argument or snapshot label contains a loaded secret")
				}
			}
		}
	}
	return nil
}

func (c *Client) Environment() []string {
	base := c.config.BaseEnvironment
	if base == nil {
		base = os.Environ()
	}
	return c.EnvironmentFrom(base)
}

func (c *Client) EnvironmentFrom(base []string) []string {
	overrides := map[string]string{
		"RESTIC_PASSWORD_FILE":  c.config.PasswordFile,
		"AWS_ACCESS_KEY_ID":     c.config.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY": c.config.SecretAccessKey,
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			env = append(env, entry)
			continue
		}
		if _, overridden := overrides[key]; !overridden {
			env = append(env, entry)
		}
	}
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}

func (c *Client) Run(ctx context.Context, command string, args ...string) (Result, error) {
	if c == nil {
		return Result{}, errors.New("restic client is nil")
	}
	cmdArgs, err := c.Arguments(command, args...)
	if err != nil {
		return Result{}, err
	}
	callCtx, cancel, err := resilience.WithTimeout(ctx, c.config.Timeout)
	if err != nil {
		return Result{}, err
	}
	defer cancel()

	cmd := exec.CommandContext(callCtx, c.config.Binary, cmdArgs...)
	cmd.Env = c.Environment()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	result := Result{
		Stdout: []byte(c.redact(stdout.String())),
		Stderr: []byte(c.redact(stderr.String())),
	}
	if err == nil {
		return result, nil
	}
	if ctxErr := callCtx.Err(); ctxErr != nil {
		return result, &CommandError{Class: failure.Transient, Err: ctxErr, Stderr: string(result.Stderr)}
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return result, &CommandError{Class: failure.Permanent, Err: err, Stderr: string(result.Stderr)}
	}
	exitCode := exitErr.ExitCode()
	class := classifyExitCode(exitCode, string(result.Stderr))
	return result, &CommandError{
		ExitCode: exitCode,
		Class:    class,
		Err:      err,
		Stderr:   string(result.Stderr),
	}
}

func (c *Client) RunJSON(ctx context.Context, command string, args ...string) ([]json.RawMessage, error) {
	result, err := c.Run(ctx, command, args...)
	if err != nil {
		return nil, err
	}
	messages, err := ParseJSONOutput(result.Stdout)
	if err != nil {
		return nil, fmt.Errorf("parse restic %s JSON output: %w", command, err)
	}
	return messages, nil
}

func (c *Client) redact(value string) string {
	secrets := append(append([]string(nil), c.config.Redactions...), c.config.AccessKeyID, c.config.SecretAccessKey)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		encoded, err := json.Marshal(secret)
		if err == nil {
			value = strings.ReplaceAll(value, string(encoded[1:len(encoded)-1]), "[REDACTED]")
		}
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	return value
}

func ParseJSONOutput(data []byte) ([]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	messages := make([]json.RawMessage, 0)
	sawValue := false
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		sawValue = true
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		if raw[0] == '[' {
			var values []json.RawMessage
			if err := json.Unmarshal(raw, &values); err != nil {
				return nil, err
			}
			for _, value := range values {
				if len(bytes.TrimSpace(value)) == 0 || bytes.TrimSpace(value)[0] != '{' {
					return nil, errors.New("restic JSON arrays must contain objects")
				}
			}
			messages = append(messages, values...)
			continue
		}
		if raw[0] != '{' {
			return nil, errors.New("restic JSON output must contain objects or arrays of objects")
		}
		messages = append(messages, raw)
	}
	if !sawValue {
		return nil, errors.New("restic JSON output is empty")
	}
	return messages, nil
}

func classifyExitCode(exitCode int, stderr string) failure.Class {
	if exitCode == 11 {
		return failure.Transient
	}
	message := strings.ToLower(stderr)
	for _, fragment := range []string{
		"timeout", "connection refused", "connection reset", "network is unreachable",
		"no such host", "temporary failure", "tls handshake", "too many requests",
	} {
		if strings.Contains(message, fragment) {
			return failure.Transient
		}
	}
	if strings.Contains(message, "status code 408") ||
		strings.Contains(message, "status code 429") ||
		resticServerFailureStatus.MatchString(message) {
		return failure.Transient
	}
	return failure.Permanent
}

var resticServerFailureStatus = regexp.MustCompile(`status code 5[0-9][0-9]`)

type CommandError struct {
	ExitCode int
	Class    failure.Class
	Err      error
	Stderr   string
}

func (e *CommandError) Error() string {
	if e.ExitCode != 0 {
		return fmt.Sprintf("restic exited with code %d: %s", e.ExitCode, strings.TrimSpace(e.Stderr))
	}
	if e.Stderr != "" {
		return fmt.Sprintf("restic command failed: %s", strings.TrimSpace(e.Stderr))
	}
	return fmt.Sprintf("restic command failed: %v", e.Err)
}

func (e *CommandError) Unwrap() error {
	return e.Err
}

func (e *CommandError) FailureClass() failure.Class {
	return e.Class
}
