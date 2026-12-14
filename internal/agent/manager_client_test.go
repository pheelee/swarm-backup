package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type deadlineDoer struct {
	calls chan managerDeadline
}

type managerDeadline struct {
	path      string
	remaining time.Duration
}

func (d deadlineDoer) Do(request *http.Request) (*http.Response, error) {
	deadline, ok := request.Context().Deadline()
	if !ok {
		d.calls <- managerDeadline{path: request.URL.Path}
	} else {
		d.calls <- managerDeadline{path: request.URL.Path, remaining: time.Until(deadline)}
	}
	body := `{}`
	if request.URL.Path == "/v1/quiesce" {
		body = `{"lease":"lease-id","ttl_seconds":90,"max_until":"2026-12-11T16:00:00Z","services":[]}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}, nil
}

func TestManagerRequestsHaveBoundedDeadlines(t *testing.T) {
	client, err := NewManagerQuiescer("http://manager", "token")
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan managerDeadline, 100)
	client.client = deadlineDoer{calls: calls}
	client.renewInterval = 20 * time.Millisecond
	lease, err := client.Acquire(context.Background(), "volume:db", "node-id")
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantPath string) {
		t.Helper()
		limits := map[string]time.Duration{
			"/v1/quiesce": managerAcquireTimeout, "/v1/renew": managerRequestTimeout,
			"/v1/release": managerReleaseTimeout,
		}
		for {
			select {
			case call := <-calls:
				limit := limits[call.path]
				if limit == 0 || call.remaining <= 0 || call.remaining > limit {
					t.Fatalf("manager request has an invalid deadline: %+v", call)
				}
				if call.path == wantPath {
					return
				}
			case <-time.After(time.Second):
				t.Fatalf("manager request %s did not occur", wantPath)
			}
		}
	}
	check("/v1/quiesce")
	check("/v1/renew")
	if err := lease.Release(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	check("/v1/release")
}

func TestManagerQuiescerAcquiresRenewsAndReleasesLease(t *testing.T) {
	var renewals atomic.Int32
	var released atomic.Bool
	renewed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer manager-token" {
			t.Errorf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/v1/quiesce":
			var body struct {
				Target      string `json:"target"`
				NodeID      string `json:"node_id"`
				Purpose     string `json:"purpose"`
				Consistency string `json:"consistency"`
				RequestID   string `json:"request_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Target != "volume:db" || body.NodeID != "node-uuid" ||
				body.Purpose != "backup" || body.Consistency != "stop" || body.RequestID == "" {
				t.Errorf("quiesce request = %+v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"lease":"0123456789abcdef0123456789abcdef","ttl_seconds":90,"max_until":"2026-12-11T16:00:00Z","services":["service-id"]}`))
		case "/v1/renew":
			renewals.Add(1)
			select {
			case renewed <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ttl_seconds":90,"max_until":"2026-12-11T16:00:00Z"}`))
		case "/v1/release":
			var body struct {
				Lease   string `json:"lease"`
				Result  string `json:"result"`
				Message string `json:"message"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Lease != "0123456789abcdef0123456789abcdef" ||
				body.Result != "failed" || body.Message != "backup failed" {
				t.Errorf("release request = %+v", body)
			}
			released.Store(true)
			_, _ = w.Write([]byte(`{"status":"released"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	quiescer, err := NewManagerQuiescer(server.URL, "manager-token")
	if err != nil {
		t.Fatal(err)
	}
	quiescer.renewInterval = 5 * time.Millisecond
	lease, err := quiescer.Acquire(context.Background(), "volume:db", "node-uuid")
	if err != nil {
		t.Fatal(err)
	}
	if services := lease.Services(); len(services) != 1 || services[0] != "service-id" {
		t.Fatalf("manager lease lost the quiesced service IDs: %v", services)
	}
	select {
	case <-renewed:
	case <-time.After(time.Second):
		t.Fatal("lease renewal was not sent")
	}
	if renewals.Load() == 0 {
		t.Fatal("lease renewal was not sent")
	}
	if err := lease.Release(context.Background(), errors.New("backup failed")); err != nil {
		t.Fatal(err)
	}
	if !released.Load() {
		t.Fatal("release request was not sent")
	}
}

func TestManagerQuiescerAcquiresRestorePurpose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/quiesce":
			var body struct {
				Purpose string `json:"purpose"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Purpose != "restore" {
				t.Errorf("lease purpose = %q, want restore", body.Purpose)
			}
			_, _ = w.Write([]byte(`{"lease":"0123456789abcdef0123456789abcdef","ttl_seconds":90,"max_until":"2026-12-11T16:00:00Z","services":[]}`))
		case "/v1/release":
			_, _ = w.Write([]byte(`{"status":"released"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	quiescer, err := NewManagerQuiescer(server.URL, "manager-token")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := quiescer.AcquireForPurpose(context.Background(), "volume:db", "node-uuid", "restore")
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := quiescer.AcquireForPurpose(context.Background(), "volume:db", "node-uuid", "prune"); err == nil {
		t.Fatal("manager accepted unsupported lease purpose")
	}
}

func TestNilManagerQuiescerFailsWithoutPanic(t *testing.T) {
	var quiescer *ManagerQuiescer
	if _, err := quiescer.AcquireForPurpose(
		context.Background(), "volume:db", "node-uuid", "backup",
	); err == nil {
		t.Fatal("nil manager quiescer was accepted")
	}
}

func TestManagerQuiescerRenewalFailureCancelsLease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/quiesce":
			_, _ = w.Write([]byte(`{"lease":"0123456789abcdef0123456789abcdef","ttl_seconds":90,"max_until":"2026-12-11T16:00:00Z","services":[]}`))
		case "/v1/renew":
			http.Error(w, "expired", http.StatusNotFound)
		case "/v1/release":
			_, _ = w.Write([]byte(`{"status":"released"}`))
		}
	}))
	defer server.Close()
	quiescer, err := NewManagerQuiescer(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	quiescer.renewInterval = time.Millisecond
	lease, err := quiescer.Acquire(context.Background(), "volume:db", "node-uuid")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-lease.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("lease context did not cancel after renewal failure")
	}
	if lease.Err() == nil {
		t.Fatal("lease renewal error was not retained")
	}
	if err := lease.Release(context.Background(), lease.Err()); err == nil {
		t.Fatal("Release did not report the failed lease renewal")
	}
}

func TestManagerQuiescerRejectsInvalidConfiguration(t *testing.T) {
	for _, test := range []struct {
		url   string
		token string
	}{
		{"", "token"},
		{"ftp://manager", "token"},
		{"http://manager/api?token=x", "token"},
		{"http://manager", ""},
	} {
		if _, err := NewManagerQuiescer(test.url, test.token); err == nil {
			t.Errorf("NewManagerQuiescer(%q, %q) succeeded", test.url, test.token)
		}
	}
}
