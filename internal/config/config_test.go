package config

import (
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VolumeRoot != "/var/lib/docker/volumes" || cfg.Schedule != "0 2 * * *" ||
		cfg.LockWait != 30*time.Minute || cfg.Jitter != time.Hour ||
		cfg.DefaultRetention != (Retention{Daily: 7, Weekly: 4}) ||
		cfg.StaleAfter != 36*time.Hour || cfg.PruneSchedule != "0 5 * * *" ||
		cfg.SafetyKeep != 30*24*time.Hour || cfg.CheckDataSubsets != 30 ||
		cfg.ManagerURL != "http://sb-manager:8080" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigOverrides(t *testing.T) {
	cfg, err := Parse(map[string]string{
		"SB_REPOSITORY":              "s3:https://s3.example.test/bucket/repo",
		"SB_S3_BUCKET_LOOKUP":        "path",
		"SB_VOLUME_ROOT":             "/mnt/docker/volumes",
		"SB_LOCK_WAIT":               "5m",
		"SB_SCHEDULE":                "30 1 * * *",
		"SB_JITTER":                  "10m",
		"SB_DEFAULT_RETENTION":       "14/8",
		"SB_STALE_AFTER":             "48h",
		"SB_PRUNE_SCHEDULE":          "0 6 * * *",
		"SB_SAFETY_KEEP":             "45d",
		"SB_CHECK_READ_DATA_SUBSETS": "12",
		"SB_MANAGER_URL":             "https://manager.example.test:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repository == "" || cfg.S3BucketLookup != "path" || cfg.DefaultRetention.String() != "14/8" ||
		cfg.PruneSchedule != "0 6 * * *" || cfg.SafetyKeep != 45*24*time.Hour ||
		cfg.CheckDataSubsets != 12 {
		t.Fatalf("configuration overrides were not applied: %+v", cfg)
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]string
	}{
		{name: "relative volume root", values: map[string]string{"SB_VOLUME_ROOT": "volumes"}},
		{name: "bad lock wait", values: map[string]string{"SB_LOCK_WAIT": "soon"}},
		{name: "zero stale age", values: map[string]string{"SB_STALE_AFTER": "0s"}},
		{name: "negative jitter", values: map[string]string{"SB_JITTER": "-1m"}},
		{name: "invalid cron", values: map[string]string{"SB_SCHEDULE": "every night"}},
		{name: "invalid prune cron", values: map[string]string{"SB_PRUNE_SCHEDULE": "every night"}},
		{name: "invalid bucket lookup", values: map[string]string{"SB_S3_BUCKET_LOOKUP": "virtual"}},
		{name: "manager url user info", values: map[string]string{"SB_MANAGER_URL": "http://user:pass@manager"}},
		{name: "bad retention", values: map[string]string{"SB_DEFAULT_RETENTION": "7/-1"}},
		{name: "zero safety retention", values: map[string]string{"SB_SAFETY_KEEP": "0d"}},
		{name: "bad safety retention", values: map[string]string{"SB_SAFETY_KEEP": "lots"}},
		{name: "sub-hour seconds safety retention", values: map[string]string{"SB_SAFETY_KEEP": "1s"}},
		{name: "sub-hour minutes safety retention", values: map[string]string{"SB_SAFETY_KEEP": "30m"}},
		{name: "fractional hour safety retention", values: map[string]string{"SB_SAFETY_KEEP": "1h30m"}},
		{name: "zero data check cycle", values: map[string]string{"SB_CHECK_READ_DATA_SUBSETS": "0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse(tt.values); err == nil {
				t.Fatal("Parse() returned no error")
			}
		})
	}
}

func TestRequireRepository(t *testing.T) {
	if err := (Config{}).RequireRepository(); err == nil {
		t.Fatal("RequireRepository() accepted an empty repository")
	}
	if err := (Config{Repository: "s3:bucket"}).RequireRepository(); err != nil {
		t.Fatal(err)
	}
}

func TestParseRetention(t *testing.T) {
	tests := []struct {
		value string
		want  Retention
		bad   bool
	}{
		{value: "7/4", want: Retention{Daily: 7, Weekly: 4}},
		{value: "0/2", want: Retention{Weekly: 2}},
		{value: "7/4x", bad: true},
		{value: "7", bad: true},
		{value: " 7/4", bad: true},
		{value: "-1/4", bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got, err := ParseRetention(tt.value)
			if tt.bad {
				if err == nil {
					t.Fatal("ParseRetention() returned no error")
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("ParseRetention() = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestParseVolumeLabels(t *testing.T) {
	fallback := Retention{Daily: 7, Weekly: 4}
	settings, err := ParseVolumeLabels(map[string]string{
		"backup.enable":      "true",
		"backup.retention":   "14/8",
		"backup.consistency": "stop",
		"backup.exclude":     "/cache;logs/**",
		"unrelated.label":    "value",
	}, fallback)
	if err != nil {
		t.Fatal(err)
	}
	if !settings.Enabled || settings.Retention.String() != "14/8" ||
		settings.Consistency != ConsistencyStop || len(settings.Excludes) != 2 {
		t.Fatalf("unexpected settings: %+v", settings)
	}
}

func TestParseVolumeLabelsRejectsInvalidValues(t *testing.T) {
	for _, labels := range []map[string]string{
		{"backup.enable": "yes"},
		{"backup.retention": "bad"},
		{"backup.consistency": "eventual"},
		{"backup.exclude": "bad["},
		{"backup.exclude": "../outside"},
		{"backup.exclude": "good\n--exclude /outside"},
		{"backup.typo": "value"},
	} {
		if _, err := ParseVolumeLabels(labels, Retention{Daily: 7, Weekly: 4}); err == nil {
			t.Errorf("ParseVolumeLabels(%v) returned no error", labels)
		}
	}
}

func TestParseVolumeLabelsDefaultsToOptOutAndCrash(t *testing.T) {
	settings, err := ParseVolumeLabels(nil, Retention{Daily: 7, Weekly: 4})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Enabled || settings.Consistency != ConsistencyCrash || settings.Retention.String() != "7/4" {
		t.Fatalf("unexpected default settings: %+v", settings)
	}
}

func TestParseConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoInit ||
		cfg.GRPCListenAddress != ":9090" ||
		cfg.ManagerGRPCAddr != "sb-manager:9090" ||
		cfg.UIListenAddress != ":8080" ||
		cfg.CheckStatusFile != "/var/lib/swarm-backup/data-check.json" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	custom, err := Parse(map[string]string{
		"SB_AUTO_INIT":           "true",
		"SB_GRPC_LISTEN_ADDRESS": "127.0.0.1:9443",
		"SB_MANAGER_GRPC_ADDR":   "manager.internal:9443",
		"SB_UI_LISTEN_ADDRESS":   "0.0.0.0:8443",
		"SB_CHECK_STATUS_FILE":   "/var/lib/custom/check.json",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !custom.AutoInit ||
		custom.GRPCListenAddress != "127.0.0.1:9443" ||
		custom.ManagerGRPCAddr != "manager.internal:9443" ||
		custom.UIListenAddress != "0.0.0.0:8443" ||
		custom.CheckStatusFile != "/var/lib/custom/check.json" {
		t.Fatalf("unexpected parsed values: %+v", custom)
	}

	for _, bad := range []map[string]string{
		{"SB_AUTO_INIT": "yes"},
		{"SB_GRPC_LISTEN_ADDRESS": "9090"},
		{"SB_MANAGER_GRPC_ADDR": ":9090"},
		{"SB_UI_LISTEN_ADDRESS": "not-an-addr"},
		{"SB_CHECK_STATUS_FILE": "relative/check.json"},
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%v) succeeded, want error", bad)
		}
	}
}
