package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"sync"
	"time"
)

var validKey = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

type Field struct {
	Key   string
	Value any
}

type Logger struct {
	mu     sync.Mutex
	out    io.Writer
	now    func() time.Time
	redact func(string) string
}

func New(out io.Writer) *Logger {
	return &Logger{out: out, now: time.Now}
}

func NewRedacting(out io.Writer, redact func(string) string) *Logger {
	return &Logger{out: out, now: time.Now, redact: redact}
}

func F(key string, value any) Field {
	return Field{Key: key, Value: value}
}

func (l *Logger) Log(level, message string, fields ...Field) error {
	if l == nil || l.out == nil {
		return errors.New("log writer is nil")
	}
	if level == "" {
		return errors.New("log level is empty")
	}

	var line bytes.Buffer
	values := append([]Field{
		F("time", l.now().UTC().Format(time.RFC3339Nano)),
		F("level", level),
		F("msg", message),
	}, fields...)
	seen := make(map[string]struct{}, len(values))
	for i, field := range values {
		if !validKey.MatchString(field.Key) {
			return fmt.Errorf("invalid log field key %q", field.Key)
		}
		if _, ok := seen[field.Key]; ok {
			return fmt.Errorf("duplicate log field key %q", field.Key)
		}
		seen[field.Key] = struct{}{}
		if i > 0 {
			line.WriteByte(' ')
		}
		line.WriteString(field.Key)
		line.WriteByte('=')
		value := fmt.Sprint(field.Value)
		if l.redact != nil {
			value = l.redact(value)
		}
		line.WriteString(strconv.Quote(value))
	}
	line.WriteByte('\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.out.Write(line.Bytes())
	if err != nil {
		return err
	}
	if n != line.Len() {
		return io.ErrShortWrite
	}
	return nil
}

func (l *Logger) Info(message string, fields ...Field) error {
	return l.Log("info", message, fields...)
}

func (l *Logger) Error(message string, fields ...Field) error {
	return l.Log("error", message, fields...)
}
