package jobs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const maxProtocolLineBytes = 4 << 20

type JobResult struct {
	Task     string
	ExitCode int
	Data     json.RawMessage
	Error    string
}

type protocolEvent struct {
	Type     string          `json:"type"`
	Task     string          `json:"task,omitempty"`
	Message  string          `json:"message,omitempty"`
	ExitCode *int            `json:"exit_code,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Error    string          `json:"error,omitempty"`
}

type protocolCapture struct {
	output  io.Writer
	raw     bytes.Buffer
	pending bytes.Buffer
}

func (c *protocolCapture) Write(value []byte) (int, error) {
	if c.raw.Len()+len(value) > maxJobLogBytes {
		return 0, fmt.Errorf("job task logs exceed %d bytes", maxJobLogBytes)
	}
	if _, err := c.raw.Write(value); err != nil {
		return 0, err
	}
	if c.output == nil {
		return len(value), nil
	}
	if _, err := c.pending.Write(value); err != nil {
		return 0, err
	}
	for {
		line, err := c.pending.ReadString('\n')
		if err != nil {
			_, _ = c.pending.WriteString(line)
			break
		}
		var event protocolEvent
		if json.Unmarshal([]byte(line), &event) == nil &&
			(event.Type == "progress" || event.Type == "log") && event.Message != "" {
			if _, err := fmt.Fprintf(c.output, "job: %s\n", event.Message); err != nil {
				return 0, err
			}
		}
	}
	return len(value), nil
}

func (c *protocolCapture) bytes() []byte {
	return append([]byte(nil), c.raw.Bytes()...)
}

func ParseResult(reader io.Reader, expectedTask string) (JobResult, error) {
	if reader == nil {
		return JobResult{}, errors.New("job protocol reader is required")
	}
	if expectedTask == "" {
		return JobResult{}, errors.New("expected job task is required")
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxProtocolLineBytes)
	var result *JobResult
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			return JobResult{}, fmt.Errorf("job protocol line %d is empty", lineNumber)
		}
		if result != nil {
			return JobResult{}, fmt.Errorf("job protocol contains data after final result at line %d", lineNumber)
		}
		var event protocolEvent
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&event); err != nil {
			return JobResult{}, fmt.Errorf("decode job protocol line %d: %w", lineNumber, err)
		}
		var trailing any
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			if err == nil {
				return JobResult{}, fmt.Errorf("job protocol line %d contains multiple JSON values", lineNumber)
			}
			return JobResult{}, fmt.Errorf("decode trailing job protocol data at line %d: %w", lineNumber, err)
		}
		switch event.Type {
		case "progress", "log":
			if event.ExitCode != nil || len(event.Data) != 0 || event.Task != "" || event.Error != "" {
				return JobResult{}, fmt.Errorf("job protocol event at line %d has result-only fields", lineNumber)
			}
		case "result":
			if event.Task != expectedTask {
				return JobResult{}, fmt.Errorf("job result task %q does not match expected task %q", event.Task, expectedTask)
			}
			if event.ExitCode == nil || *event.ExitCode < 0 || *event.ExitCode > 255 {
				return JobResult{}, fmt.Errorf("job result at line %d has an invalid exit code", lineNumber)
			}
			if len(event.Data) > 0 && !json.Valid(event.Data) {
				return JobResult{}, fmt.Errorf("job result at line %d has malformed data", lineNumber)
			}
			result = &JobResult{
				Task:     event.Task,
				ExitCode: *event.ExitCode,
				Data:     append(json.RawMessage(nil), event.Data...),
				Error:    event.Error,
			}
		default:
			return JobResult{}, fmt.Errorf("job protocol line %d has unknown event type %q", lineNumber, event.Type)
		}
	}
	if err := scanner.Err(); err != nil {
		return JobResult{}, fmt.Errorf("read job protocol: %w", err)
	}
	if result == nil {
		return JobResult{}, errors.New("job protocol has no final result")
	}
	if result.ExitCode == 0 && result.Task == "snapshots" {
		if _, err := result.Snapshots(); err != nil {
			return JobResult{}, err
		}
	}
	return *result, nil
}

func (r JobResult) Snapshots() ([]json.RawMessage, error) {
	if r.Task != "snapshots" {
		return nil, errors.New("job result is not a snapshots result")
	}
	if r.ExitCode != 0 {
		return nil, fmt.Errorf("snapshots job exited with code %d", r.ExitCode)
	}
	if len(r.Data) == 0 || bytes.Equal(bytes.TrimSpace(r.Data), []byte("null")) {
		return nil, errors.New("successful snapshots result is missing its JSON array")
	}
	var snapshots []json.RawMessage
	if err := json.Unmarshal(r.Data, &snapshots); err != nil || snapshots == nil {
		return nil, errors.New("successful snapshots result must contain a JSON array")
	}
	for index, snapshot := range snapshots {
		snapshot = bytes.TrimSpace(snapshot)
		if len(snapshot) == 0 || snapshot[0] != '{' || !json.Valid(snapshot) {
			return nil, fmt.Errorf("snapshots result entry %d is not a JSON object", index)
		}
	}
	return snapshots, nil
}
