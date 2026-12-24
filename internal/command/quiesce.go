package command

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/dockeroperator"
	"github.com/pheelee/swarm-backup/internal/failure"
	managerapi "github.com/pheelee/swarm-backup/internal/manager"
	"github.com/pheelee/swarm-backup/internal/repository"
	"github.com/pheelee/swarm-backup/internal/secrets"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

const (
	managerTokenPath     = "/run/secrets/sb_manager_token"
	managerActionTimeout = 10 * time.Second
)

type quiesceCommandOptions struct {
	Target  string
	Node    string
	Purpose string
	DryRun  bool
}

type releaseLeaseOptions struct {
	Lease  string
	Result string
	DryRun bool
	Renew  bool
}

func parseQuiesceCommandArgs(args []string) (quiesceCommandOptions, releaseLeaseOptions, bool, error) {
	usageError := func(message string) (quiesceCommandOptions, releaseLeaseOptions, bool, error) {
		return quiesceCommandOptions{}, releaseLeaseOptions{}, false, fmt.Errorf("%w: %s", repository.ErrUsage, message)
	}
	if len(args) < 2 || args[0] != "quiesce" {
		return usageError("expected quiesce <target> --node <hostname> --purpose backup|restore [--dry-run] or quiesce release <lease> [--result ok|failed] [--dry-run]")
	}
	if args[1] == "renew" {
		if len(args) != 3 || !validQuiesceLeaseID(args[2]) {
			return usageError("expected quiesce renew <32-character lease ID>")
		}
		return quiesceCommandOptions{}, releaseLeaseOptions{Lease: args[2], Renew: true}, true, nil
	}
	if args[1] == "release" {
		if len(args) < 3 || !validQuiesceLeaseID(args[2]) {
			return usageError("expected quiesce release <32-character lease ID> [--result ok|failed] [--dry-run]")
		}
		options := releaseLeaseOptions{Lease: args[2], Result: "ok"}
		seen := map[string]bool{}
		for index := 3; index < len(args); index++ {
			switch args[index] {
			case "--result":
				if seen[args[index]] || index+1 >= len(args) {
					return usageError("--result requires ok or failed and may appear once")
				}
				seen[args[index]] = true
				index++
				options.Result = args[index]
				if options.Result != "ok" && options.Result != "failed" {
					return usageError("--result must be ok or failed")
				}
			case "--dry-run":
				if seen[args[index]] {
					return usageError("--dry-run may appear only once")
				}
				seen[args[index]] = true
				options.DryRun = true
			default:
				return usageError("unknown quiesce release option " + args[index])
			}
		}
		return quiesceCommandOptions{}, options, true, nil
	}
	if _, err := snapshot.PathForTarget(args[1]); err != nil || !strings.HasPrefix(args[1], "volume:") {
		return usageError("quiesce target must be a named volume")
	}
	options := quiesceCommandOptions{Target: args[1]}
	seen := map[string]bool{}
	for index := 2; index < len(args); index++ {
		switch args[index] {
		case "--node", "--purpose":
			flag := args[index]
			if seen[flag] || index+1 >= len(args) {
				return usageError(flag + " requires a value and may appear once")
			}
			seen[flag] = true
			index++
			value := args[index]
			if strings.TrimSpace(value) == "" {
				return usageError(flag + " requires a non-empty value")
			}
			if flag == "--node" {
				if len(value) > 255 || strings.ContainsAny(value, "\r\n\t ,=&|()") {
					return usageError("--node requires a valid hostname")
				}
				options.Node = value
			} else {
				options.Purpose = value
			}
		case "--dry-run":
			if seen[args[index]] {
				return usageError("--dry-run may appear only once")
			}
			seen[args[index]] = true
			options.DryRun = true
		default:
			return usageError("unknown quiesce option " + args[index])
		}
	}
	if options.Node == "" || (options.Purpose != "backup" && options.Purpose != "restore") {
		return usageError("quiesce requires --node and --purpose backup|restore")
	}
	return options, releaseLeaseOptions{}, false, nil
}

func runQuiesceCommand(ctx context.Context, args []string) int {
	quiesce, release, isRelease, err := parseQuiesceCommandArgs(args)
	if err != nil {
		_ = writeCommandError("sb", err)
		return commandExitCode(err)
	}
	cfg, err := config.FromEnv()
	if err == nil {
		err = config.ValidateManagerURL(cfg.ManagerURL)
	}
	if err != nil {
		_ = writeCommandError("sb quiesce", err)
		return commandExitCode(err)
	}
	tokenPath := strings.TrimSpace(os.Getenv("SB_MANAGER_TOKEN_FILE"))
	if tokenPath == "" {
		tokenPath = managerTokenPath
	}
	store, err := secrets.Load(map[string]string{"manager API token": tokenPath})
	if err != nil {
		_ = writeCommandError("sb quiesce", err)
		return 1
	}
	token, err := store.Get("manager API token")
	if err != nil {
		_ = writeCommandError("sb quiesce", err)
		return 1
	}
	if isRelease {
		err = executeReleaseLease(ctx, cfg.ManagerURL, token, release, os.Stdout)
	} else {
		err = executeQuiesce(ctx, cfg.ManagerURL, token, quiesce, os.Stdout)
	}
	if err != nil {
		_ = writeCommandError("sb quiesce", store.RedactError(err))
		return commandExitCode(err)
	}
	return 0
}

func executeQuiesce(ctx context.Context, managerURL, token string, options quiesceCommandOptions, output io.Writer) error {
	if output == nil {
		return errors.New("quiesce output is required")
	}
	docker, err := dockeroperator.NewClient()
	if err != nil {
		return fmt.Errorf("create Docker client for quiesce node selection: %w", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, managerActionTimeout)
	nodes, err := docker.NodeList(callCtx, swarm.NodeListOptions{})
	cancel()
	if err != nil {
		return fmt.Errorf("list Swarm nodes for quiesce: %w", err)
	}
	nodeID := ""
	for _, node := range nodes {
		if node.Description.Hostname == options.Node && node.Status.State == swarm.NodeStateReady && node.ID != "" {
			if nodeID != "" {
				return fmt.Errorf("multiple ready Swarm nodes have hostname %q", options.Node)
			}
			nodeID = node.ID
		}
	}
	if nodeID == "" {
		return fmt.Errorf("Swarm node %q is not ready or does not exist", options.Node)
	}
	requestID, err := newQuiesceRequestID()
	if err != nil {
		return err
	}
	request := managerapi.QuiesceRequest{
		Target: options.Target, NodeID: nodeID, Purpose: options.Purpose,
		Consistency: "stop", RequestID: requestID,
	}
	path := "/v1/quiesce"
	if options.DryRun {
		path = "/v1/quiesce/preview"
	}
	var response map[string]any
	if err := postManagerAPI(ctx, managerURL, path, token, request, &response); err != nil {
		return err
	}
	result := map[string]any{"dry_run": options.DryRun, "node": options.Node}
	for key, value := range response {
		result[key] = value
	}
	return json.NewEncoder(output).Encode(result)
}

func executeReleaseLease(ctx context.Context, managerURL, token string, options releaseLeaseOptions, output io.Writer) error {
	if output == nil {
		return errors.New("lease output is required")
	}
	if options.Renew {
		response := map[string]any{}
		if err := postManagerAPI(ctx, managerURL, "/v1/renew", token, map[string]string{"lease": options.Lease}, &response); err != nil {
			return err
		}
		response["renewed"] = true
		return json.NewEncoder(output).Encode(response)
	}
	path := "/v1/release"
	body := map[string]string{"lease": options.Lease, "result": options.Result}
	var response map[string]any
	if options.DryRun {
		path = "/v1/lease"
		body = map[string]string{"lease": options.Lease}
	} else if err := postManagerAPI(ctx, managerURL, path, token, body, &response); err != nil {
		return err
	}
	if options.DryRun {
		if err := postManagerAPI(ctx, managerURL, path, token, body, &response); err != nil {
			return err
		}
		response["dry_run"] = true
	} else {
		response["dry_run"] = false
	}
	return json.NewEncoder(output).Encode(response)
}

type managerAPIError struct {
	status  int
	message string
}

func (e *managerAPIError) Error() string {
	return fmt.Sprintf("manager API returned HTTP %d: %s", e.status, e.message)
}
func (e *managerAPIError) FailureClass() failure.Class {
	if e.status == http.StatusTooManyRequests || e.status >= http.StatusInternalServerError {
		return failure.Transient
	}
	return failure.Permanent
}

func postManagerAPI(ctx context.Context, managerURL, path, token string, requestBody any, responseBody any) error {
	encoded, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("encode manager API request: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, managerActionTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, strings.TrimRight(managerURL, "/")+path, strings.NewReader(string(encoded)))
	if err != nil {
		return fmt.Errorf("create manager API request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: managerActionTimeout, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("call manager API %s: %w", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		message, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
		if readErr != nil {
			return fmt.Errorf("manager API %s returned HTTP %d: %w", path, response.StatusCode, readErr)
		}
		return &managerAPIError{status: response.StatusCode, message: strings.TrimSpace(string(message))}
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(responseBody); err != nil {
		return fmt.Errorf("decode manager API %s response: %w", path, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("manager API returned multiple JSON values")
	}
	return nil
}

func validQuiesceLeaseID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func newQuiesceRequestID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate quiesce request ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}
