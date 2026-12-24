package manager

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandlerHealthAndBearerAuthorization(t *testing.T) {
	handler, err := NewHandler("manager-secret")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		method     string
		path       string
		auth       string
		wantStatus int
	}{
		{name: "health is unauthenticated", method: http.MethodGet, path: "/healthz", wantStatus: http.StatusOK},
		{name: "health method restriction", method: http.MethodPost, path: "/healthz", wantStatus: http.StatusMethodNotAllowed},
		{name: "quiesce requires token", method: http.MethodPost, path: "/v1/quiesce", wantStatus: http.StatusUnauthorized},
		{name: "preview requires token", method: http.MethodPost, path: "/v1/quiesce/preview", wantStatus: http.StatusUnauthorized},
		{name: "lease inspect requires token", method: http.MethodPost, path: "/v1/lease", wantStatus: http.StatusUnauthorized},
		{name: "wrong token refused", method: http.MethodPost, path: "/v1/quiesce", auth: "Bearer wrong", wantStatus: http.StatusUnauthorized},
		{name: "authorized unsupported operation", method: http.MethodPost, path: "/v1/quiesce", auth: "Bearer manager-secret", wantStatus: http.StatusNotImplemented},
		{name: "non-api path hidden", method: http.MethodGet, path: "/private", wantStatus: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			if test.auth != "" {
				request.Header.Set("Authorization", test.auth)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("HTTP status = %d, want %d", response.Code, test.wantStatus)
			}
		})
	}
}

func TestHandlerRequiresToken(t *testing.T) {
	if _, err := NewHandler(""); err == nil {
		t.Fatal("NewHandler accepted an empty token")
	}
}

func TestHealthAcceptsOnlyOKResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if err := Health(context.Background(), server.URL); err != nil {
		t.Fatal(err)
	}
}

func TestHealthRejectsNonOKResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	if err := Health(context.Background(), server.URL); err == nil {
		t.Fatal("Health accepted an unavailable manager")
	}
}

func TestServeStartsAndStopsWithContext(t *testing.T) {
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- Serve(ctx, address, "token")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		healthCtx, healthCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := Health(healthCtx, "http://"+address+"/healthz")
		healthCancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("manager server did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Serve() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manager server did not stop after context cancellation")
	}
}
