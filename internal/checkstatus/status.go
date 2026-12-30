package checkstatus

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const DefaultPath = "/var/lib/swarm-backup/data-check.json"

const (
	Passed = "passed"
	Failed = "failed"
)

type Record struct {
	Status       string    `json:"status"`
	CheckedAt    time.Time `json:"checked_at"`
	Subset       int       `json:"subset"`
	TotalSubsets int       `json:"total_subsets"`
}

func Read(path string) (Record, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return Record{}, errors.New("data-check status path must be absolute and clean")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, errors.New("data-check status file is invalid")
	}
	if err := record.Validate(); err != nil {
		return Record{}, err
	}
	return record, nil
}

func Write(path string, record Record) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("data-check status path must be absolute and clean")
	}
	if err := record.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode data-check status: %w", err)
	}
	data = append(data, '\n')
	file, err := os.CreateTemp(filepath.Dir(path), ".data-check-status-*")
	if err != nil {
		return fmt.Errorf("create data-check status file: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		_ = os.Remove(tempPath)
	}()
	if err := file.Chmod(0o644); err != nil {
		_ = file.Close()
		return fmt.Errorf("set data-check status permissions: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write data-check status: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync data-check status: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close data-check status: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish data-check status: %w", err)
	}
	return nil
}

func (r Record) Validate() error {
	if r.Status != Passed && r.Status != Failed {
		return errors.New("data-check status must be passed or failed")
	}
	if r.CheckedAt.IsZero() || r.CheckedAt.Location() == nil {
		return errors.New("data-check timestamp is required")
	}
	if r.Subset < 1 || r.TotalSubsets < 1 || r.Subset > r.TotalSubsets {
		return errors.New("data-check subset is invalid")
	}
	return nil
}

func Detail(record Record) string {
	state := "passed"
	if record.Status == Failed {
		state = "failed"
	}
	return strings.TrimSpace(fmt.Sprintf("Restic integrity check %s for data subset %d of %d.", state, record.Subset, record.TotalSubsets))
}
