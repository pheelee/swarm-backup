package jobs

import (
	"strings"
	"testing"
)

func TestParseSnapshotsResultRequiresExplicitArray(t *testing.T) {
	result, err := ParseResult(strings.NewReader(
		"{\"type\":\"progress\",\"message\":\"loaded\"}\n"+
			"{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0,\"data\":[]}\n",
	), "snapshots")
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := result.Snapshots()
	if err != nil {
		t.Fatal(err)
	}
	if snapshots == nil || len(snapshots) != 0 {
		t.Fatalf("empty snapshot result = %#v, want explicit empty array", snapshots)
	}
}

func TestParseResultRejectsProtocolViolations(t *testing.T) {
	tests := []struct {
		name string
		data string
		task string
	}{
		{name: "missing result", data: "{\"type\":\"progress\",\"message\":\"working\"}\n", task: "backup"},
		{name: "malformed JSON", data: "{\"type\":\"result\"\n", task: "backup"},
		{name: "wrong task", data: "{\"type\":\"result\",\"task\":\"restore\",\"exit_code\":0}\n", task: "backup"},
		{name: "missing exit code", data: "{\"type\":\"result\",\"task\":\"backup\"}\n", task: "backup"},
		{name: "multiple values", data: "{\"type\":\"progress\"} {}\n", task: "backup"},
		{name: "unknown fields", data: "{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0,\"extra\":true}\n", task: "backup"},
		{name: "duplicate result", data: "{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0}\n{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0}\n", task: "backup"},
		{name: "event after result", data: "{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0}\n{\"type\":\"log\",\"message\":\"late\"}\n", task: "backup"},
		{name: "blank protocol line", data: "\n{\"type\":\"result\",\"task\":\"backup\",\"exit_code\":0}\n", task: "backup"},
		{name: "unknown event", data: "{\"type\":\"debug\",\"message\":\"unexpected\"}\n", task: "backup"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ParseResult(strings.NewReader(test.data), test.task); err == nil {
				t.Fatal("ParseResult accepted invalid protocol")
			}
		})
	}
}

func TestParseResultRejectsInvalidSnapshotsData(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "missing", data: ""},
		{name: "null", data: ",\"data\":null"},
		{name: "object", data: ",\"data\":{}"},
		{name: "non-object entry", data: ",\"data\":[1]"},
		{name: "malformed JSON", data: ",\"data\":[{\"id\":]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			line := "{\"type\":\"result\",\"task\":\"snapshots\",\"exit_code\":0" + test.data + "}\n"
			if _, err := ParseResult(strings.NewReader(line), "snapshots"); err == nil {
				t.Fatal("ParseResult accepted invalid snapshots data")
			}
		})
	}
}

func TestParseResultRejectsOversizedLine(t *testing.T) {
	line := "{\"type\":\"log\",\"message\":\"" + strings.Repeat("x", maxProtocolLineBytes) + "\"}\n"
	if _, err := ParseResult(strings.NewReader(line), "backup"); err == nil {
		t.Fatal("ParseResult accepted an oversized line")
	}
}
