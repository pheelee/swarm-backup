package config

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

type Consistency string

const (
	ConsistencyCrash Consistency = "crash"
	ConsistencyStop  Consistency = "stop"
)

type VolumeSettings struct {
	Enabled     bool
	Retention   Retention
	Consistency Consistency
	Excludes    []string
}

func ParseVolumeLabels(labels map[string]string, fallback Retention) (VolumeSettings, error) {
	settings := VolumeSettings{
		Retention:   fallback,
		Consistency: ConsistencyCrash,
	}
	for key := range labels {
		if strings.HasPrefix(key, "backup.") && key != "backup.enable" && key != "backup.retention" &&
			key != "backup.consistency" && key != "backup.exclude" {
			return VolumeSettings{}, fmt.Errorf("unsupported volume label %q", key)
		}
	}
	if value, ok := labels["backup.enable"]; ok {
		switch value {
		case "true":
			settings.Enabled = true
		case "false":
		default:
			return VolumeSettings{}, errors.New("backup.enable must be true or false")
		}
	}
	if value, ok := labels["backup.retention"]; ok {
		retention, err := ParseRetention(value)
		if err != nil {
			return VolumeSettings{}, fmt.Errorf("backup.retention: %w", err)
		}
		settings.Retention = retention
	}
	if value, ok := labels["backup.consistency"]; ok {
		switch Consistency(value) {
		case ConsistencyCrash, ConsistencyStop:
			settings.Consistency = Consistency(value)
		default:
			return VolumeSettings{}, fmt.Errorf("backup.consistency must be %q or %q", ConsistencyCrash, ConsistencyStop)
		}
	}
	if value, ok := labels["backup.exclude"]; ok {
		excludes, err := ParseExcludes(value)
		if err != nil {
			return VolumeSettings{}, fmt.Errorf("backup.exclude: %w", err)
		}
		settings.Excludes = excludes
	}
	return settings, nil
}

func ParseExcludes(value string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	patterns := strings.Split(value, ";")
	for _, pattern := range patterns {
		if pattern == "" || strings.ContainsAny(pattern, "\x00\r\n") {
			return nil, errors.New("exclude patterns must be non-empty and contain no NUL bytes or line breaks")
		}
		for _, segment := range strings.Split(strings.TrimPrefix(pattern, "/"), "/") {
			if segment == ".." {
				return nil, fmt.Errorf("exclude pattern %q escapes the volume root", pattern)
			}
		}
		if _, err := path.Match(pattern, "validation-probe"); err != nil {
			return nil, fmt.Errorf("invalid exclude pattern %q: %w", pattern, err)
		}
	}
	return patterns, nil
}
