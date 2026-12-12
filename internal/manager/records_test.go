package manager

import (
	"testing"
	"time"
)

func TestQuiesceRecordsRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	replicas := uint64(3)
	tests := []QuiesceRecord{
		{Kind: "replicas", Prev: &replicas, At: now, Target: "volume:db"},
		{Kind: "constraint", Added: "node.id!=node-1", At: now, Target: "volume:cache"},
	}
	for _, test := range tests {
		encoded, err := EncodeQuiesceRecord(test)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeQuiesceRecord(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if got.Kind != test.Kind || got.Target != test.Target || !got.At.Equal(test.At) ||
			got.Added != test.Added || !sameUint64(got.Prev, test.Prev) {
			t.Fatalf("record round-trip = %+v, want %+v", got, test)
		}
	}
}

func TestQuiesceRecordRejectsInvalidOrUnknownFields(t *testing.T) {
	for _, value := range []string{
		`{"kind":"replicas","target":"volume:db","at":"2026-12-11T12:00:00Z"}`,
		`{"kind":"constraint","target":"volume:db","at":"2026-12-11T12:00:00Z","added":"node.role==worker"}`,
		`{"kind":"constraint","target":"volume:db","at":"2026-12-11T12:00:00Z","added":"node.id!=node-1, node.role==worker"}`,
		`{"kind":"other","target":"volume:db","at":"2026-12-11T12:00:00Z"}`,
		`{"kind":"replicas","target":"volume:db","at":"2026-12-11T12:00:00Z","prev":1,"unexpected":true}`,
		`{"kind":"replicas","target":"volume:db","at":"2026-12-11T12:00:00Z","prev":1} {}`,
	} {
		if _, err := DecodeQuiesceRecord(value); err == nil {
			t.Errorf("DecodeQuiesceRecord(%s) returned no error", value)
		}
	}
}

func TestQuiesceLabelAndVersionValidation(t *testing.T) {
	label, err := QuiesceLabel("0123456789abcdef0123456789abcdef")
	if err != nil || label != "swarm-backup.quiesce.0123456789abcdef0123456789abcdef" {
		t.Fatalf("QuiesceLabel() = %q, %v", label, err)
	}
	for _, id := range []string{"", "not-hex", "0123456789ABCDEF0123456789ABCDEF"} {
		if _, err := QuiesceLabel(id); err == nil {
			t.Errorf("QuiesceLabel(%q) returned no error", id)
		}
	}
	if got, err := DecodeQuiesceVersion(EncodeQuiesceVersion(42)); err != nil || got != 42 {
		t.Fatalf("version round-trip = %d, %v", got, err)
	}
	if _, err := DecodeQuiesceVersion("-1"); err == nil {
		t.Fatal("DecodeQuiesceVersion accepted a negative value")
	}
}

func sameUint64(left, right *uint64) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
