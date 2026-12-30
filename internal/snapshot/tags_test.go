package snapshot

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
)

func testMetadata() Metadata {
	return Metadata{
		Target:        "volume:db",
		Node:          "worker-1",
		Kind:          KindBackup,
		VolumeCreated: 1700000000,
		Retention:     config.Retention{Daily: 7, Weekly: 4},
		Consistency:   config.ConsistencyCrash,
		Labels: map[string]string{
			"backup.enable":      "true",
			"backup.retention":   "7/4",
			"backup.consistency": "crash",
			"backup.exclude":     "cache,temporary",
		},
	}
}

func TestBuildAndParseTagsRoundTrip(t *testing.T) {
	want := testMetadata()
	want.Root = &RootMetadata{
		UID: 123, GID: 456, Mode: uint32(0o40750),
		ModTime: time.Date(2026, 12, 11, 12, 30, 45, 123, time.UTC),
	}
	tags, err := BuildTags(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range tags {
		if strings.Contains(tag, ",") {
			t.Errorf("tag %q contains a comma", tag)
		}
	}
	got, err := ParseTags(tags)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseTags() = %#v, want %#v", got, want)
	}
}

func TestParseTagsRejectsIncompleteRootMetadata(t *testing.T) {
	tags, err := BuildTags(testMetadata())
	if err != nil {
		t.Fatal(err)
	}
	tags = append(tags, "rootuid=1")
	if _, err := ParseTags(tags); err == nil {
		t.Fatal("ParseTags() accepted incomplete root metadata")
	}
}

func TestTagLabelsCodecRoundTripAndCharset(t *testing.T) {
	labels := map[string]string{
		"backup.enable":  "true",
		"backup.exclude": "a,b;with spaces",
	}
	encoded, err := EncodeLabels(labels)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(encoded, "+/=") {
		t.Fatalf("encoded tag is not raw URL-safe base64: %q", encoded)
	}
	got, err := DecodeLabels(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, labels) {
		t.Fatalf("DecodeLabels() = %#v, want %#v", got, labels)
	}
}

func TestBackupLabelsFiltersApplicationLabels(t *testing.T) {
	labels := map[string]string{
		"backup.enable": "true",
		"app.owner":     "database",
	}
	filtered := BackupLabels(labels)
	if !reflect.DeepEqual(filtered, map[string]string{"backup.enable": "true"}) {
		t.Fatalf("BackupLabels() = %v", filtered)
	}
	if labels["app.owner"] != "database" {
		t.Fatalf("BackupLabels() mutated input: %v", labels)
	}
}

func TestPathForTarget(t *testing.T) {
	got, err := PathForTarget("volume:db-data")
	if err != nil {
		t.Fatal(err)
	}
	if got != "/source/volumes/db-data/_data" {
		t.Fatalf("PathForTarget() = %q", got)
	}
	for _, target := range []string{"db", "volume:", "volume:../outside", "bind:db"} {
		if _, err := PathForTarget(target); err == nil {
			t.Errorf("PathForTarget(%q) returned no error", target)
		}
	}
}

func TestParseTagsRejectsMalformedAndDuplicateValues(t *testing.T) {
	valid, err := BuildTags(testMetadata())
	if err != nil {
		t.Fatal(err)
	}
	duplicate := append(append([]string(nil), valid...), "kind=safety")
	if _, err := ParseTags(duplicate); err == nil {
		t.Fatal("ParseTags() accepted duplicate keys")
	}
	missing := append([]string(nil), valid[1:]...)
	if _, err := ParseTags(missing); err == nil {
		t.Fatal("ParseTags() accepted missing marker")
	}
}

func TestDecodeLabelsRejectsInvalidCodecData(t *testing.T) {
	for _, value := range []string{"", "***", "eyJub25iYWNrIjoi eWVzIn0"} {
		if _, err := DecodeLabels(value); err == nil {
			t.Errorf("DecodeLabels(%q) returned no error", value)
		}
	}
}

func TestPathForTargetRejectsAnonymousVolumes(t *testing.T) {
	anon := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if !IsAnonymousVolumeName(anon) {
		t.Fatalf("IsAnonymousVolumeName(%q) = false, want true", anon)
	}
	if _, err := PathForTarget("volume:" + anon); err == nil {
		t.Fatalf("PathForTarget accepted anonymous 64-hex volume %q", anon)
	}
	for _, valid := range []string{"db_data", "deadbeef", anon[:63], anon + "0", "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"} {
		if IsAnonymousVolumeName(valid) {
			t.Errorf("IsAnonymousVolumeName(%q) = true, want false", valid)
		}
		if _, err := PathForTarget("volume:" + valid); err != nil {
			t.Errorf("PathForTarget(volume:%s) unexpected error: %v", valid, err)
		}
	}
}
