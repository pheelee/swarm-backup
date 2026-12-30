package alerts

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

func TestNotifySendsEveryFailureEvent(t *testing.T) {
	var requests atomic.Int32
	var messages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		messages = append(messages, string(body))
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := newTestClient(t, server.URL, nil)
	events := []Event{
		BackupFailed, StopTargetSkipped, TargetSkippedInvalid, PruneFailed, CheckFailed,
		RestoreFailed, QuiesceFailed, QuiesceUndoFailed, RecoverySweepFailed,
		TargetStale, TargetDuplicate,
	}
	for _, event := range events {
		if err := client.Notify(context.Background(), Alert{
			Event: event, Target: "volume:db", Node: "worker-1",
			ErrorClass: failure.Transient, Message: "operation timed out",
		}); err != nil {
			t.Fatalf("Notify(%q): %v", event, err)
		}
	}
	if got := requests.Load(); got != int32(len(events)) {
		t.Fatalf("sent %d requests, want %d", got, len(events))
	}
	headings := []string{
		"🚨 Backup failed",
		"⏭️ Backup skipped (stop consistency)",
		"⚠️ Invalid target skipped",
		"🧹 Prune failed",
		"🔍 Repository check failed",
		"♻️ Restore failed",
		"⏸️ Service quiesce failed",
		"🔄 Service resume failed",
		"🛠️ Recovery sweep failed",
		"⏳ Backup is stale",
		"⚠️ Duplicate active copies detected",
	}
	for i, event := range events {
		for _, field := range []string{
			headings[i], "📦 Target: volume:db", "🖥️ Node: worker-1",
			"⚠️ Error class: transient", "💬 Details: operation timed out",
		} {
			if !strings.Contains(messages[i], field) {
				t.Errorf("event %q message %q does not contain %q", event, messages[i], field)
			}
		}
		for _, structuredField := range []string{"event=", "target=", "node=", "error_class=", "error="} {
			if strings.Contains(messages[i], structuredField) {
				t.Errorf("event %q message contains structured field %q: %q", event, structuredField, messages[i])
			}
		}
	}
}

func TestFormatAggregatedBackupFailures(t *testing.T) {
	message, err := Format(Alert{
		Event: BackupFailed, Target: "multiple", Node: "worker-1",
		ErrorClass: failure.Transient,
		Message:    "volume:db — connection timed out\nvolume:uploads — permission denied",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "🚨 Backup failed\n" +
		"🖥️ Node: worker-1\n" +
		"⚠️ Error class: transient\n" +
		"📋 Failed targets:\n" +
		"• volume:db — connection timed out\n" +
		"• volume:uploads — permission denied"
	if message != want {
		t.Fatalf("Format() = %q, want %q", message, want)
	}
}

func TestNotifyRejectsSuccessWithoutSending(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := newTestClient(t, server.URL, nil)
	if err := client.Notify(context.Background(), Alert{Event: Event("success")}); err == nil {
		t.Fatal("Notify() accepted a success event")
	}
	if requests.Load() != 0 {
		t.Fatal("success notification was sent")
	}
}

func TestNotifyRetriesTransientFailuresWithBound(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := newTestClient(t, server.URL, nil)
	if err := client.Notify(context.Background(), Alert{Event: BackupFailed, ErrorClass: failure.Transient}); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("sent %d requests, want 3 bounded attempts", got)
	}
}

func TestDeliveryFailureIsLoggedButDoesNotFailOperation(t *testing.T) {
	var requests atomic.Int32
	var logs bytes.Buffer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := newTestClient(t, server.URL, &logs)
	client.retryPolicy.MaxAttempts = 2
	if err := client.Notify(context.Background(), Alert{Event: RestoreFailed, ErrorClass: failure.Transient}); err != nil {
		t.Fatalf("delivery failure was returned to the operation: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("sent %d requests, want 2", requests.Load())
	}
	if !strings.Contains(logs.String(), "alert delivery failed") ||
		!strings.Contains(logs.String(), `event="restore_failed"`) {
		t.Fatalf("delivery failure was not logged: %s", logs.String())
	}
}

func TestNotifyHasBoundedDeliveryTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var logs bytes.Buffer
	client := newTestClientWithTimeout(t, server.URL, &logs, 10*time.Millisecond)
	client.retryPolicy.MaxAttempts = 1
	start := time.Now()
	if err := client.Notify(context.Background(), Alert{Event: CheckFailed, ErrorClass: failure.Transient}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Notify() took %s past its bounded timeout", elapsed)
	}
	if !strings.Contains(logs.String(), "alert delivery failed") {
		t.Fatal("timed-out delivery was not logged")
	}
}

func TestAlertDeliveryRedactsURL(t *testing.T) {
	var logs bytes.Buffer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	secretURL := strings.Replace(server.URL, "http://", "generic+http://", 1) + "/token-secret"
	client := newTestClient(t, secretURL, &logs)
	client.retryPolicy.MaxAttempts = 1
	if err := client.Notify(context.Background(), Alert{Event: BackupFailed, ErrorClass: failure.Permanent}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "token-secret") {
		t.Fatalf("delivery URL leaked to logs: %s", logs.String())
	}
}

func TestNotifyRedactsFieldsBeforeFormattingAndFailureLogging(t *testing.T) {
	const secret = "secret\"with\nnewline"
	var logs bytes.Buffer
	var message string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		message = string(body)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	client := newTestClient(t, server.URL, &logs)
	client.retryPolicy.MaxAttempts = 1
	client.redact = func(value string) string { return strings.ReplaceAll(value, secret, "[REDACTED]") }
	if err := client.Notify(context.Background(), Alert{
		Event: BackupFailed, Target: "volume:" + secret, Node: secret,
		ErrorClass: failure.Permanent, Message: "failed: " + secret,
	}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{message, logs.String()} {
		if strings.Contains(value, "secret") || !strings.Contains(value, "[REDACTED]") {
			t.Fatalf("secret was exposed or not redacted: %q", value)
		}
	}
}

func TestFormatRejectsInvalidAlert(t *testing.T) {
	if _, err := Format(Alert{Event: "success"}); err == nil {
		t.Fatal("Format() accepted non-failure event")
	}
	if _, err := Format(Alert{Event: BackupFailed, ErrorClass: "unknown"}); err == nil {
		t.Fatal("Format() accepted unknown error class")
	}
	if _, err := Format(Alert{Event: BackupFailed}); err == nil {
		t.Fatal("Format() accepted missing error class")
	}
}

func newTestClient(t *testing.T, url string, out io.Writer) *Client {
	return newTestClientWithTimeout(t, url, out, 500*time.Millisecond)
}

func newTestClientWithTimeout(t *testing.T, url string, out io.Writer, timeout time.Duration) *Client {
	t.Helper()
	if !strings.HasPrefix(url, "generic+") {
		url = strings.Replace(url, "http://", "generic+http://", 1)
	}
	if out == nil {
		out = io.Discard
	}
	client, err := New(Config{
		DeliveryURL: url,
		Timeout:     timeout,
		RetryPolicy: resilience.Policy{
			MaxAttempts: 3, InitialDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
		},
		Logger: logging.New(out),
	})
	if err != nil {
		t.Fatal(fmt.Errorf("New(): %w", err))
	}
	return client
}
