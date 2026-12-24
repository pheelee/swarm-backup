package manager

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

func NewHandler(token string) (http.Handler, error) {
	return newHandler(token, nil)
}

func NewHandlerWithQuiescer(token string, quiescer *Quiescer) (http.Handler, error) {
	if quiescer == nil {
		return nil, errors.New("manager quiescer is required")
	}
	return newHandler(token, quiescer)
}

func newHandler(token string, quiescer *Quiescer) (http.Handler, error) {
	if token == "" {
		return nil, errors.New("manager API token is required")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		if !authorized(r.Header.Get("Authorization"), token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if quiescer != nil {
			serveQuiesceAPI(w, r, quiescer)
			return
		}
		http.Error(w, "manager operation is not available", http.StatusNotImplemented)
	})
	return mux, nil
}

func Serve(ctx context.Context, address, token string) error {
	if ctx == nil {
		return errors.New("manager server context is required")
	}
	if strings.TrimSpace(address) == "" {
		return errors.New("manager listen address is required")
	}
	handler, err := NewHandler(token)
	if err != nil {
		return err
	}
	return serve(ctx, address, handler)
}

func ServeWithQuiescer(ctx context.Context, address, token string, quiescer *Quiescer) error {
	if ctx == nil {
		return errors.New("manager server context is required")
	}
	if strings.TrimSpace(address) == "" {
		return errors.New("manager listen address is required")
	}
	handler, err := NewHandlerWithQuiescer(token, quiescer)
	if err != nil {
		return err
	}
	return serve(ctx, address, handler)
}

func serve(ctx context.Context, address string, handler http.Handler) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen for manager API: %w", err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	shutdown := make(chan struct{})
	shutdownErr := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			shutdownErr <- server.Shutdown(shutdownCtx)
		case <-shutdown:
		}
	}()
	err = server.Serve(listener)
	close(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		if ctx.Err() != nil {
			if err := <-shutdownErr; err != nil {
				return fmt.Errorf("shut down manager API: %w", err)
			}
		}
		return nil
	}
	return fmt.Errorf("serve manager API: %w", err)
}

func serveQuiesceAPI(w http.ResponseWriter, r *http.Request, quiescer *Quiescer) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/v1/quiesce/preview":
		var request QuiesceRequest
		if err := decodeAPIRequest(w, r, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Consistency != "stop" {
			http.Error(w, "only stop consistency can be quiesced", http.StatusForbidden)
			return
		}
		if err := request.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		preview, err := quiescer.Preview(r.Context(), request)
		if err != nil {
			switch {
			case errors.Is(err, ErrTargetBusy), errors.Is(err, ErrServiceNoLongerConsumesTarget):
				http.Error(w, err.Error(), http.StatusConflict)
			case errors.Is(err, ErrLimitReached):
				w.Header().Set("Retry-After", "1")
				http.Error(w, err.Error(), http.StatusTooManyRequests)
			case errors.Is(err, ErrOwnedService):
				http.Error(w, err.Error(), http.StatusForbidden)
			case errors.Is(err, context.DeadlineExceeded):
				http.Error(w, err.Error(), http.StatusGatewayTimeout)
			default:
				http.Error(w, err.Error(), http.StatusBadGateway)
			}
			return
		}
		writeJSON(w, http.StatusOK, preview)
	case "/v1/quiesce":
		var request QuiesceRequest
		if err := decodeAPIRequest(w, r, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Consistency != "stop" {
			http.Error(w, "only stop consistency can be quiesced", http.StatusForbidden)
			return
		}
		if err := request.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lease, err := quiescer.Quiesce(r.Context(), request)
		if err != nil {
			switch {
			case errors.Is(err, ErrTargetBusy):
				http.Error(w, err.Error(), http.StatusConflict)
			case errors.Is(err, ErrServiceNoLongerConsumesTarget):
				http.Error(w, err.Error(), http.StatusConflict)
			case errors.Is(err, ErrLimitReached):
				w.Header().Set("Retry-After", "1")
				http.Error(w, err.Error(), http.StatusTooManyRequests)
			case errors.Is(err, context.DeadlineExceeded):
				http.Error(w, err.Error(), http.StatusGatewayTimeout)
			case errors.Is(err, ErrOwnedService):
				http.Error(w, err.Error(), http.StatusForbidden)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"lease": lease.ID, "ttl_seconds": secondsRemaining(lease.ExpiresAt),
			"max_until": lease.MaxUntil, "services": lease.Services,
		})
	case "/v1/lease":
		var request struct {
			Lease string `json:"lease"`
		}
		if err := decodeAPIRequest(w, r, &request); err != nil || request.Lease == "" {
			http.Error(w, "lease is required", http.StatusBadRequest)
			return
		}
		lease, err := quiescer.InspectLease(request.Lease)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"lease": lease.ID, "target": lease.Target, "node_id": lease.NodeID,
			"purpose": lease.Purpose, "expires_at": lease.ExpiresAt,
			"max_until": lease.MaxUntil, "services": lease.Services,
		})
	case "/v1/renew":
		var request struct {
			Lease string `json:"lease"`
		}
		if err := decodeAPIRequest(w, r, &request); err != nil || request.Lease == "" {
			http.Error(w, "lease is required", http.StatusBadRequest)
			return
		}
		lease, err := quiescer.Renew(request.Lease)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ttl_seconds": secondsRemaining(lease.ExpiresAt), "max_until": lease.MaxUntil,
		})
	case "/v1/release":
		var request struct {
			Lease   string `json:"lease"`
			Result  string `json:"result"`
			Message string `json:"message"`
		}
		if err := decodeAPIRequest(w, r, &request); err != nil || request.Lease == "" {
			http.Error(w, "lease is required", http.StatusBadRequest)
			return
		}
		if request.Result != "ok" && request.Result != "failed" {
			http.Error(w, "result must be ok or failed", http.StatusBadRequest)
			return
		}
		if err := quiescer.ReleaseWithMessage(r.Context(), request.Lease, request.Result, request.Message); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "released"})
	default:
		http.NotFound(w, r)
	}
}

func decodeAPIRequest(w http.ResponseWriter, r *http.Request, destination any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func secondsRemaining(expiresAt time.Time) int64 {
	seconds := int64(time.Until(expiresAt).Seconds())
	if seconds < 0 {
		return 0
	}
	return seconds
}

func authorized(header, token string) bool {
	scheme, supplied, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || supplied == "" || strings.ContainsAny(supplied, " \t\r\n") {
		supplied = ""
	}
	expectedHash := sha256.Sum256([]byte(token))
	suppliedHash := sha256.Sum256([]byte(supplied))
	return subtle.ConstantTimeCompare(expectedHash[:], suppliedHash[:]) == 1 && supplied != ""
}

func Health(ctx context.Context, address string) error {
	if ctx == nil {
		return errors.New("health-check context is required")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return fmt.Errorf("create manager health request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("request manager health: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		closeErr := response.Body.Close()
		return errors.Join(fmt.Errorf("manager health returned HTTP %d", response.StatusCode), closeErr)
	}
	if err := response.Body.Close(); err != nil {
		return fmt.Errorf("close manager health response: %w", err)
	}
	return nil
}
