package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

const (
	defaultManagerRenewInterval = 30 * time.Second
	managerRequestTimeout       = 10 * time.Second
	managerAcquireTimeout       = 6 * time.Minute
	managerReleaseTimeout       = 30 * time.Second
)

type ManagerQuiescer struct {
	baseURL       string
	token         string
	client        httpDoer
	renewInterval time.Duration
	retryPolicy   resilience.Policy
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func NewManagerQuiescer(baseURL, token string) (*ManagerQuiescer, error) {
	if err := config.ValidateManagerURL(baseURL); err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("manager API token is required")
	}
	return &ManagerQuiescer{
		baseURL:       strings.TrimRight(baseURL, "/"),
		token:         token,
		client:        &http.Client{},
		renewInterval: defaultManagerRenewInterval,
		retryPolicy: resilience.Policy{
			MaxAttempts: 3, InitialDelay: 200 * time.Millisecond, MaxDelay: 2 * time.Second,
		},
	}, nil
}

func (q *ManagerQuiescer) Acquire(ctx context.Context, target, nodeID string) (Lease, error) {
	return q.AcquireForPurpose(ctx, target, nodeID, "backup")
}

func (q *ManagerQuiescer) AcquireForPurpose(
	ctx context.Context,
	target, nodeID, purpose string,
) (Lease, error) {
	if q == nil {
		return nil, errors.New("manager quiescer is required")
	}
	if ctx == nil || target == "" || nodeID == "" {
		return nil, errors.New("manager lease context, target and node ID are required")
	}
	if purpose != "backup" && purpose != "restore" {
		return nil, errors.New("manager lease purpose must be backup or restore")
	}
	requestID, err := newManagerRequestID()
	if err != nil {
		return nil, err
	}
	acquireCtx, cancel := context.WithTimeout(ctx, managerAcquireTimeout)
	defer cancel()
	body, err := json.Marshal(struct {
		Target      string `json:"target"`
		NodeID      string `json:"node_id"`
		Purpose     string `json:"purpose"`
		Consistency string `json:"consistency"`
		RequestID   string `json:"request_id"`
	}{target, nodeID, purpose, "stop", requestID})
	if err != nil {
		return nil, fmt.Errorf("encode manager quiesce request: %w", err)
	}
	var response struct {
		Lease      string    `json:"lease"`
		TTLSeconds int       `json:"ttl_seconds"`
		MaxUntil   time.Time `json:"max_until"`
		Services   []string  `json:"services"`
	}
	if err := q.post(acquireCtx, "/v1/quiesce", body, &response); err != nil {
		return nil, fmt.Errorf("request manager quiesce lease: %w", err)
	}
	if response.Lease == "" {
		return nil, errors.New("manager returned an empty lease ID")
	}
	leaseCtx, leaseCancel := context.WithCancel(ctx)
	lease := &managerLease{
		client: q, id: response.Lease, target: target, nodeID: nodeID,
		ctx: leaseCtx, cancel: leaseCancel, done: make(chan struct{}),
		services: response.Services,
	}
	go lease.renewLoop()
	return lease, nil
}

func (q *ManagerQuiescer) post(ctx context.Context, path string, body []byte, destination any) error {
	return resilience.Retry(ctx, q.retryPolicy, func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, q.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("create manager API request: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+q.token)
		request.Header.Set("Content-Type", "application/json")
		response, err := q.client.Do(request)
		if err != nil {
			return markManagerTransportError(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			message, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
			statusErr := managerStatusError{status: response.StatusCode, message: strings.TrimSpace(string(message))}
			if readErr != nil {
				return errors.Join(statusErr, readErr)
			}
			return statusErr
		}
		if destination == nil {
			_, err := io.Copy(io.Discard, response.Body)
			return err
		}
		decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(destination); err != nil {
			return fmt.Errorf("decode manager API response: %w", err)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			if err != nil {
				return fmt.Errorf("decode manager API response trailer: %w", err)
			}
			return errors.New("manager API response contains multiple JSON values")
		}
		return nil
	})
}

type managerStatusError struct {
	status  int
	message string
}

func (e managerStatusError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("manager API returned HTTP %d", e.status)
	}
	return fmt.Sprintf("manager API returned HTTP %d: %s", e.status, e.message)
}

func (e managerStatusError) FailureClass() failure.Class {
	if e.status == http.StatusGatewayTimeout {
		return failure.Permanent
	}
	if e.status == http.StatusTooManyRequests || e.status >= http.StatusInternalServerError {
		return failure.Transient
	}
	return failure.Permanent
}

func markManagerTransportError(err error) error {
	return failure.MarkTransient(err)
}

func newManagerRequestID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate manager request ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

type managerLease struct {
	client   *ManagerQuiescer
	id       string
	target   string
	nodeID   string
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	services []string

	mu          sync.Mutex
	renewErr    error
	released    bool
	releaseErr  error
	releaseDone chan struct{}
}

func (l *managerLease) Context() context.Context {
	return l.ctx
}

func (l *managerLease) Services() []string {
	return append([]string(nil), l.services...)
}

func (l *managerLease) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.renewErr
}

func (l *managerLease) renewLoop() {
	defer close(l.done)
	ticker := time.NewTicker(l.client.renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(l.ctx, managerRequestTimeout)
			body, err := json.Marshal(struct {
				Lease string `json:"lease"`
			}{l.id})
			if err == nil {
				err = l.client.post(ctx, "/v1/renew", body, nil)
			}
			cancel()
			if err != nil {
				if l.ctx.Err() != nil {
					return
				}
				l.mu.Lock()
				l.renewErr = fmt.Errorf("renew manager lease for %s: %w", l.target, err)
				l.mu.Unlock()
				l.cancel()
				return
			}
		}
	}
}

func (l *managerLease) Release(ctx context.Context, result error) error {
	if ctx == nil {
		return errors.New("manager lease release context is required")
	}
	l.mu.Lock()
	if l.released {
		done := l.releaseDone
		l.mu.Unlock()
		<-done
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.releaseErr
	}
	l.released = true
	l.releaseDone = make(chan struct{})
	releaseDone := l.releaseDone
	l.cancel()
	l.mu.Unlock()
	<-l.done

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), managerReleaseTimeout)
	defer cancel()
	resultText, message := "ok", ""
	if result != nil {
		resultText, message = "failed", result.Error()
	}
	body, err := json.Marshal(struct {
		Lease   string `json:"lease"`
		Result  string `json:"result"`
		Message string `json:"message,omitempty"`
	}{l.id, resultText, message})
	if err == nil {
		err = l.client.post(releaseCtx, "/v1/release", body, nil)
	}
	if leaseErr := l.Err(); leaseErr != nil {
		err = errors.Join(err, leaseErr)
	}
	l.mu.Lock()
	l.releaseErr = err
	l.mu.Unlock()
	close(releaseDone)
	return err
}
