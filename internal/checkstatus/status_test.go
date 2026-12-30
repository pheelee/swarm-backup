package checkstatus

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteReadStatusAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	want := Record{Status: Passed, CheckedAt: time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC), Subset: 5, TotalSubsets: 30}
	if err := Write(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CheckedAt.Equal(want.CheckedAt) || got.Status != want.Status || got.Subset != want.Subset || got.TotalSubsets != want.TotalSubsets {
		t.Fatalf("record=%+v want=%+v", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("status file mode=%o want=644", info.Mode().Perm())
	}
}

func TestReadRejectsInvalidStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(path, []byte(`{"status":"unknown","checked_at":"2026-12-26T05:00:00Z","subset":1,"total_subsets":30}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path); err == nil {
		t.Fatal("Read accepted invalid status")
	}
}

func TestValidateRejectsInvalidRecords(t *testing.T) {
	tests := []Record{
		{},
		{Status: "unknown", CheckedAt: time.Now(), Subset: 1, TotalSubsets: 30},
		{Status: Passed, CheckedAt: time.Now(), Subset: 0, TotalSubsets: 30},
		{Status: Failed, CheckedAt: time.Now(), Subset: 31, TotalSubsets: 30},
	}
	for _, record := range tests {
		if err := record.Validate(); err == nil {
			t.Errorf("Validate accepted %+v", record)
		}
	}
}
