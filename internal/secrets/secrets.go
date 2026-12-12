package secrets

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

type Store struct {
	values  map[string]string
	secrets []string
}

func Load(paths map[string]string) (*Store, error) {
	values := make(map[string]string, len(paths))
	for name, path := range paths {
		if name == "" {
			return nil, errors.New("secret name is empty")
		}
		if path == "" {
			return nil, fmt.Errorf("secret %q has an empty file path", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read secret %q: %w", name, err)
		}
		value := strings.TrimSuffix(string(data), "\n")
		value = strings.TrimSuffix(value, "\r")
		if value == "" {
			return nil, fmt.Errorf("secret %q is empty", name)
		}
		values[name] = value
	}

	return New(values)
}

func New(values map[string]string) (*Store, error) {
	copyValues := make(map[string]string, len(values))
	for name, value := range values {
		if name == "" {
			return nil, errors.New("secret name is empty")
		}
		if value == "" {
			return nil, fmt.Errorf("secret %q is empty", name)
		}
		copyValues[name] = value
	}
	redactions := make([]string, 0, len(values))
	for _, value := range copyValues {
		redactions = append(redactions, value)
	}
	sort.Slice(redactions, func(i, j int) bool {
		return len(redactions[i]) > len(redactions[j])
	})
	return &Store{values: copyValues, secrets: redactions}, nil
}

func (s *Store) Get(name string) (string, error) {
	if s == nil {
		return "", errors.New("secret store is nil")
	}
	value, ok := s.values[name]
	if !ok {
		return "", fmt.Errorf("secret %q is not loaded", name)
	}
	return value, nil
}

func (s *Store) Redactions() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.secrets...)
}

func (s *Store) Redact(value string) string {
	if s == nil {
		return value
	}
	for _, secret := range s.secrets {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	return value
}

func (s *Store) RedactError(err error) error {
	if err == nil {
		return nil
	}
	if s == nil {
		return err
	}
	return redactedError{err: err, message: s.Redact(err.Error())}
}

type redactedError struct {
	err     error
	message string
}

func (e redactedError) Error() string {
	return e.message
}

func (e redactedError) Unwrap() error {
	return e.err
}
