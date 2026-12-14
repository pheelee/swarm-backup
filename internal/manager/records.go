package manager

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/swarm"
)

const QuiesceVersionLabel = "swarm-backup.quiesce.version"

type QuiesceRecord struct {
	Kind             string    `json:"kind"`
	Prev             *uint64   `json:"prev,omitempty"`
	Added            string    `json:"added,omitempty"`
	At               time.Time `json:"at"`
	Target           string    `json:"target"`
	OriginalSpecHash string    `json:"original_spec_hash,omitempty"`
	QuiescedSpecHash string    `json:"quiesced_spec_hash,omitempty"`
}

func QuiesceLabel(leaseID string) (string, error) {
	if len(leaseID) != 32 {
		return "", errors.New("lease ID must be 32 lowercase hexadecimal characters")
	}
	for _, character := range leaseID {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return "", errors.New("lease ID must be 32 lowercase hexadecimal characters")
		}
	}
	return "swarm-backup.quiesce." + leaseID, nil
}

func EncodeQuiesceRecord(record QuiesceRecord) (string, error) {
	if err := validateQuiesceRecord(record); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return "", fmt.Errorf("encode quiesce record: %w", err)
	}
	return string(encoded), nil
}

func DecodeQuiesceRecord(value string) (QuiesceRecord, error) {
	var record QuiesceRecord
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return QuiesceRecord{}, fmt.Errorf("decode quiesce record: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return QuiesceRecord{}, fmt.Errorf("decode quiesce record trailing data: %w", err)
		}
		return QuiesceRecord{}, errors.New("decode quiesce record: trailing JSON value")
	}
	if err := validateQuiesceRecord(record); err != nil {
		return QuiesceRecord{}, err
	}
	return record, nil
}

func EncodeQuiesceVersion(version uint64) string {
	return strconv.FormatUint(version, 10)
}

func DecodeQuiesceVersion(value string) (uint64, error) {
	version, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("decode quiesce service version: %w", err)
	}
	return version, nil
}

func quiesceSpecHash(spec swarm.ServiceSpec) (string, error) {
	labels := make(map[string]string, len(spec.Labels))
	for key, value := range spec.Labels {
		if !strings.HasPrefix(key, quiesceRecordPrefix) {
			labels[key] = value
		}
	}
	spec.Labels = labels
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode quiesce service specification: %w", err)
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

func validateQuiesceRecord(record QuiesceRecord) error {
	if record.Target == "" || record.At.IsZero() {
		return errors.New("quiesce record requires a target and timestamp")
	}
	if record.OriginalSpecHash != "" || record.QuiescedSpecHash != "" {
		for _, value := range []string{record.OriginalSpecHash, record.QuiescedSpecHash} {
			decoded, err := hex.DecodeString(value)
			if err != nil || len(decoded) != sha256.Size || value != strings.ToLower(value) {
				return errors.New("quiesce record requires valid original and quiesced spec hashes")
			}
		}
	}
	switch record.Kind {
	case "replicas":
		if record.Prev == nil || record.Added != "" {
			return errors.New("replica quiesce record requires prev and forbids added")
		}
	case "constraint":
		nodeID := strings.TrimPrefix(record.Added, "node.id!=")
		if record.Prev != nil || nodeID == "" || !strings.HasPrefix(record.Added, "node.id!=") {
			return errors.New("constraint quiesce record requires a node.id!= constraint")
		}
		for _, character := range nodeID {
			if (character < 'a' || character > 'z') &&
				(character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') &&
				character != '_' && character != '-' && character != '.' {
				return errors.New("constraint quiesce record contains an invalid node ID")
			}
		}
	default:
		return fmt.Errorf("unknown quiesce record kind %q", record.Kind)
	}
	return nil
}
