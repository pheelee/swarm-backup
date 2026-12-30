package logging

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestLogWritesStructuredFieldsAndEscapesValues(t *testing.T) {
	var out bytes.Buffer
	logger := New(&out)
	if err := logger.Info(
		"backup failed",
		F("target", "volume:db"),
		F("node", "node-1"),
		F("lease", "lease-1"),
		F("run_id", "run-1"),
		F("operation_id", "op-1"),
		F("detail", `bad "value"`),
	); err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(out.String())
	for _, fragment := range []string{
		`time="`, `level="info"`, `msg="backup failed"`,
		`target="volume:db"`, `node="node-1"`, `lease="lease-1"`,
		`run_id="run-1"`, `operation_id="op-1"`, `detail="bad \"value\""`,
	} {
		if !strings.Contains(line, fragment) {
			t.Errorf("log line %q does not contain %q", line, fragment)
		}
	}
}

func TestLogRedactsBeforeEscaping(t *testing.T) {
	const secret = "secret\"\nvalue"
	var out bytes.Buffer
	logger := NewRedacting(&out, func(value string) string {
		return strings.ReplaceAll(value, secret, "[REDACTED]")
	})
	if err := logger.Error("failed "+secret, F("target", "volume:"+secret)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `secret`) ||
		!strings.Contains(out.String(), `msg="failed [REDACTED]"`) ||
		!strings.Contains(out.String(), `target="volume:[REDACTED]"`) {
		t.Fatalf("unexpected redacted log: %s", out.String())
	}
}

func TestLogRejectsInvalidAndDuplicateFields(t *testing.T) {
	for _, fields := range [][]Field{
		{F("bad key", "value")},
		{F("target", "one"), F("target", "two")},
		{F("level", "spoofed")},
	} {
		if err := New(&bytes.Buffer{}).Info("event", fields...); err == nil {
			t.Errorf("Info(%v) returned no error", fields)
		}
	}
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) {
	return 0, nil
}

func TestLogReturnsWriterErrors(t *testing.T) {
	want := errors.New("write failed")
	logger := New(errorWriter{err: want})
	if err := logger.Error("event"); !errors.Is(err, want) {
		t.Fatalf("Error() = %v, want %v", err, want)
	}
	if err := New(shortWriter{}).Info("event"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Info() = %v, want %v", err, io.ErrShortWrite)
	}
}

type errorWriter struct {
	err error
}

func (w errorWriter) Write([]byte) (int, error) {
	return 0, w.err
}
