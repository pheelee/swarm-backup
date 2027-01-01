package prune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pheelee/swarm-backup/internal/alerts"
	"github.com/pheelee/swarm-backup/internal/checkstatus"
	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/restic"
	"github.com/pheelee/swarm-backup/internal/snapshot"
	"github.com/robfig/cron/v3"
)

type Restic interface {
	Run(context.Context, string, ...string) (restic.Result, error)
	RunJSON(context.Context, string, ...string) ([]json.RawMessage, error)
}

type AlertSink interface {
	Notify(context.Context, alerts.Alert) error
}

type Snapshot struct {
	ID       string
	Time     time.Time
	Paths    []string
	Metadata snapshot.Metadata
}

type RetentionPlan struct {
	Target    string
	Retention config.Retention
}

type TargetStatus struct {
	Target     string
	LastBackup time.Time
}

type DuplicateStatus struct {
	Target         string
	Nodes          []string
	SnapshotCounts map[string]int
}

type ForgetPreview struct {
	Target    string `json:"target"`
	Kind      string `json:"kind"`
	Retention string `json:"retention,omitempty"`
	Output    string `json:"output"`
}

type PreviewReport struct {
	SnapshotCount int             `json:"snapshot_count"`
	Operations    []ForgetPreview `json:"forget_operations"`
	PruneNote     string          `json:"prune_note"`
}

type Analysis struct {
	Stale      []TargetStatus
	Duplicates []DuplicateStatus
}

type Service struct {
	Restic          Restic
	Alerts          AlertSink
	Logger          *logging.Logger
	Config          config.Config
	Now             func() time.Time
	CheckStatusPath string
	running         atomic.Bool
}

func New(cfg config.Config, client Restic, alertSink AlertSink, logger *logging.Logger) (*Service, error) {
	if client == nil || alertSink == nil || logger == nil {
		return nil, errors.New("prune service requires restic, alerts, and logger")
	}
	if cfg.SafetyKeep <= 0 || cfg.CheckDataSubsets <= 0 || cfg.StaleAfter <= 0 {
		return nil, errors.New("prune retention, data-check cycle, and stale threshold must be positive")
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	if _, err := parser.Parse(cfg.PruneSchedule); err != nil {
		return nil, fmt.Errorf("invalid prune schedule: %w", err)
	}
	return &Service{Restic: client, Alerts: alertSink, Logger: logger, Config: cfg, Now: time.Now}, nil
}

func ParseSnapshots(messages []json.RawMessage) ([]Snapshot, error) {
	snapshots := make([]Snapshot, 0, len(messages))
	seen := make(map[string]struct{}, len(messages))
	for index, message := range messages {
		var record struct {
			ID   string    `json:"id"`
			Time time.Time `json:"time"`
			Tags  []string  `json:"tags"`
			Paths []string  `json:"paths"`
		}
		if err := json.Unmarshal(message, &record); err != nil {
			return nil, fmt.Errorf("decode snapshot %d: %w", index, err)
		}
		if record.ID == "" || record.Time.IsZero() {
			return nil, fmt.Errorf("snapshot %d is missing an ID or timestamp", index)
		}
		if _, exists := seen[record.ID]; exists {
			return nil, fmt.Errorf("duplicate snapshot ID %q", record.ID)
		}
		metadata, err := snapshot.ParseTags(record.Tags)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s has invalid swarm-backup tags: %w", record.ID, err)
		}
		seen[record.ID] = struct{}{}
		snapshots = append(snapshots, Snapshot{ID: record.ID, Time: record.Time, Paths: record.Paths, Metadata: metadata})
	}
	return snapshots, nil
}

func RetentionPlans(snapshots []Snapshot) []RetentionPlan {
	latest := make(map[string]Snapshot)
	for _, item := range snapshots {
		if item.Metadata.Kind != snapshot.KindBackup {
			continue
		}
		current, exists := latest[item.Metadata.Target]
		if !exists || item.Time.After(current.Time) ||
			(item.Time.Equal(current.Time) && item.ID > current.ID) {
			latest[item.Metadata.Target] = item
		}
	}
	targets := make([]string, 0, len(latest))
	for target := range latest {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	plans := make([]RetentionPlan, 0, len(targets))
	for _, target := range targets {
		plans = append(plans, RetentionPlan{
			Target:    target,
			Retention: latest[target].Metadata.Retention,
		})
	}
	return plans
}

func AnalyzeSnapshots(snapshots []Snapshot, now time.Time, staleAfter time.Duration) (Analysis, error) {
	if staleAfter <= 0 {
		return Analysis{}, errors.New("stale threshold must be positive")
	}
	cutoff := now.Add(-staleAfter)
	targets := make(map[string]struct{})
	latest := make(map[string]Snapshot)
	recentByTarget := make(map[string]map[string][]Snapshot)
	for _, item := range snapshots {
		target := item.Metadata.Target
		targets[target] = struct{}{}
		if item.Metadata.Kind != snapshot.KindBackup {
			continue
		}
		current, exists := latest[target]
		if !exists || item.Time.After(current.Time) {
			latest[target] = item
		}
		if !item.Time.Before(cutoff) {
			nodes := recentByTarget[target]
			if nodes == nil {
				nodes = make(map[string][]Snapshot)
				recentByTarget[target] = nodes
			}
			nodes[item.Metadata.Node] = append(nodes[item.Metadata.Node], item)
		}
	}

	analysis := Analysis{}
	for target := range targets {
		last, hasBackup := latest[target]
		if !hasBackup || last.Time.Before(cutoff) {
			status := TargetStatus{Target: target}
			if hasBackup {
				status.LastBackup = last.Time
			}
			analysis.Stale = append(analysis.Stale, status)
		}
		if duplicate, ok := duplicateForTarget(target, recentByTarget[target]); ok {
			analysis.Duplicates = append(analysis.Duplicates, duplicate)
		}
	}
	sort.Slice(analysis.Stale, func(i, j int) bool {
		return analysis.Stale[i].Target < analysis.Stale[j].Target
	})
	sort.Slice(analysis.Duplicates, func(i, j int) bool {
		return analysis.Duplicates[i].Target < analysis.Duplicates[j].Target
	})
	return analysis, nil
}

func CheckDataSubset(now time.Time, total int) (int, error) {
	if total <= 0 {
		return 0, errors.New("data-check cycle must be positive")
	}
	utc := now.UTC()
	dayStart := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	days := dayStart.Unix() / int64(24*time.Hour/time.Second)
	subset := days % int64(total)
	if subset < 0 {
		subset += int64(total)
	}
	return int(subset) + 1, nil
}

func Preview(ctx context.Context, cfg config.Config, client Restic) (PreviewReport, error) {
	if ctx == nil || client == nil {
		return PreviewReport{}, errors.New("prune preview requires a context and restic client")
	}
	messages, err := client.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		return PreviewReport{}, fmt.Errorf("list repository snapshots for prune preview: %w", err)
	}
	snapshots, err := ParseSnapshots(messages)
	if err != nil {
		return PreviewReport{}, fmt.Errorf("parse snapshots for prune preview: %w", err)
	}
	report := PreviewReport{
		SnapshotCount: len(snapshots),
		Operations:    make([]ForgetPreview, 0),
		PruneNote:     "This preview lists snapshots the retention rules would forget. Restic pack compaction is not run and reclaimed bytes are not estimated.",
	}
	for _, plan := range RetentionPlans(snapshots) {
		args := backupForgetArgs(plan)
		args = append(args, "--dry-run")
		result, err := client.Run(ctx, "forget", args...)
		if err != nil {
			return PreviewReport{}, fmt.Errorf("preview backup retention for %s: %w", plan.Target, err)
		}
		report.Operations = append(report.Operations, ForgetPreview{
			Target: plan.Target, Kind: string(snapshot.KindBackup), Retention: plan.Retention.String(), Output: strings.TrimSpace(string(result.Stdout)),
		})
	}
	for _, target := range safetyTargets(snapshots) {
		args := safetyForgetArgs(target, cfg.SafetyKeep)
		args = append(args, "--dry-run")
		result, err := client.Run(ctx, "forget", args...)
		if err != nil {
			return PreviewReport{}, fmt.Errorf("preview safety retention for %s: %w", target, err)
		}
		report.Operations = append(report.Operations, ForgetPreview{
			Target: target, Kind: string(snapshot.KindSafety), Output: strings.TrimSpace(string(result.Stdout)),
		})
	}
	return report, nil
}

func backupForgetArgs(plan RetentionPlan) []string {
	return []string{
		"--tag", "sb,target=" + plan.Target + ",kind=backup",
		"--group-by", "paths",
		"--keep-daily", strconv.Itoa(plan.Retention.Daily),
		"--keep-weekly", strconv.Itoa(plan.Retention.Weekly),
		"--keep-last", "1",
	}
}

func safetyForgetArgs(target string, safetyKeep time.Duration) []string {
	return []string{"--tag", "sb,target=" + target + ",kind=safety", "--keep-within", resticDuration(safetyKeep)}
}

func (s *Service) Run(ctx context.Context) (Analysis, error) {
	if s == nil || s.Restic == nil || s.Alerts == nil || s.Logger == nil {
		return Analysis{}, errors.New("prune service is not initialized")
	}
	if ctx == nil {
		return Analysis{}, errors.New("prune context is required")
	}
	if !s.running.CompareAndSwap(false, true) {
		return Analysis{}, errors.New("prune run is already active")
	}
	defer s.running.Store(false)
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	started := now().UTC()
	if err := s.Logger.Info("prune run started", logging.F("component", "prune")); err != nil {
		return Analysis{}, err
	}
	if _, err := s.Restic.Run(ctx, "unlock"); err != nil {
		s.notify(ctx, alerts.PruneFailed, "", err)
		return Analysis{}, fmt.Errorf("unlock repository: %w", err)
	}
	messages, err := s.Restic.RunJSON(ctx, "snapshots", "--tag", "sb", "--json")
	if err != nil {
		s.notify(ctx, alerts.PruneFailed, "", err)
		return Analysis{}, fmt.Errorf("list repository snapshots: %w", err)
	}
	snapshots, err := ParseSnapshots(messages)
	if err != nil {
		s.notify(ctx, alerts.PruneFailed, "", err)
		return Analysis{}, fmt.Errorf("parse repository snapshots: %w", err)
	}
	analysis, err := AnalyzeSnapshots(snapshots, started, s.Config.StaleAfter)
	if err != nil {
		s.notify(ctx, alerts.PruneFailed, "", err)
		return Analysis{}, err
	}
	s.alertStatus(ctx, analysis)

	var operationErrors []error
	for _, plan := range RetentionPlans(snapshots) {
		if _, err := s.Restic.Run(ctx, "forget", backupForgetArgs(plan)...); err != nil {
			operationErrors = append(operationErrors, fmt.Errorf("forget backups for %s: %w", plan.Target, err))
			s.notify(ctx, alerts.PruneFailed, plan.Target, err)
		}
	}
	for _, target := range safetyTargets(snapshots) {
		if _, err := s.Restic.Run(ctx, "forget", safetyForgetArgs(target, s.Config.SafetyKeep)...); err != nil {
			operationErrors = append(operationErrors, fmt.Errorf("forget safety copies for %s: %w", target, err))
			s.notify(ctx, alerts.PruneFailed, target, err)
		}
	}
	if _, err := s.Restic.Run(ctx, "prune"); err != nil {
		operationErrors = append(operationErrors, fmt.Errorf("prune repository: %w", err))
		s.notify(ctx, alerts.PruneFailed, "", err)
	}
	subset, err := CheckDataSubset(started, s.Config.CheckDataSubsets)
	if err != nil {
		operationErrors = append(operationErrors, err)
	} else {
		_, checkErr := s.Restic.Run(ctx, "check", "--read-data-subset="+strconv.Itoa(subset)+"/"+strconv.Itoa(s.Config.CheckDataSubsets))
		status := checkstatus.Passed
		if checkErr != nil {
			status = checkstatus.Failed
			operationErrors = append(operationErrors, fmt.Errorf("check repository data subset %d/%d: %w", subset, s.Config.CheckDataSubsets, checkErr))
			s.notify(ctx, alerts.CheckFailed, "", checkErr)
		}
		if s.CheckStatusPath != "" {
			record := checkstatus.Record{Status: status, CheckedAt: now().UTC(), Subset: subset, TotalSubsets: s.Config.CheckDataSubsets}
			if err := checkstatus.Write(s.CheckStatusPath, record); err != nil {
				operationErrors = append(operationErrors, fmt.Errorf("persist repository check status: %w", err))
			}
		}
	}
	if err := s.Logger.Info("prune run finished",
		logging.F("component", "prune"),
		logging.F("targets", len(RetentionPlans(snapshots))),
		logging.F("stale", len(analysis.Stale)),
		logging.F("duplicates", len(analysis.Duplicates)),
	); err != nil {
		operationErrors = append(operationErrors, err)
	}
	return analysis, errors.Join(operationErrors...)
}

func (s *Service) Serve(ctx context.Context) error {
	if s == nil || s.Restic == nil || s.Alerts == nil || s.Logger == nil {
		return errors.New("prune service is not initialized")
	}
	if ctx == nil {
		return errors.New("prune context is required")
	}
	cronRunner := cron.New(cron.WithLocation(time.UTC))
	if _, err := cronRunner.AddJob(s.Config.PruneSchedule, cron.FuncJob(func() {
		if _, err := s.Run(ctx); err != nil {
			_ = s.Logger.Error("scheduled prune run failed",
				logging.F("component", "prune"),
				logging.F("error", err),
			)
		}
	})); err != nil {
		return fmt.Errorf("schedule prune job: %w", err)
	}
	cronRunner.Start()
	if err := s.Logger.Info("prune service started",
		logging.F("component", "prune"),
		logging.F("schedule", s.Config.PruneSchedule),
	); err != nil {
		cronRunner.Stop()
		return err
	}
	<-ctx.Done()
	stopped := cronRunner.Stop()
	<-stopped.Done()
	return nil
}

func (s *Service) notify(ctx context.Context, event alerts.Event, target string, err error) {
	if err == nil {
		return
	}
	if notifyErr := s.Alerts.Notify(ctx, alerts.Alert{
		Event:      event,
		Target:     target,
		ErrorClass: failure.Classify(err),
		Message:    err.Error(),
	}); notifyErr != nil {
		_ = s.Logger.Error("prune alert failed",
			logging.F("component", "prune"),
			logging.F("event", event),
			logging.F("error", notifyErr),
		)
	}
}

func (s *Service) alertStatus(ctx context.Context, analysis Analysis) {
	for _, target := range analysis.Stale {
		message := "target has no backup snapshot"
		if !target.LastBackup.IsZero() {
			message = "last backup at " + target.LastBackup.UTC().Format(time.RFC3339)
		}
		s.notify(ctx, alerts.TargetStale, target.Target, errors.New(message))
	}
	for _, duplicate := range analysis.Duplicates {
		nodes := strings.Join(duplicate.Nodes, ",")
		s.notify(ctx, alerts.TargetDuplicate, duplicate.Target,
			fmt.Errorf("multiple active copies detected on nodes %s", nodes))
	}
}

func safetyTargets(snapshots []Snapshot) []string {
	targets := make(map[string]struct{})
	for _, item := range snapshots {
		if item.Metadata.Kind == snapshot.KindSafety {
			targets[item.Metadata.Target] = struct{}{}
		}
	}
	result := make([]string, 0, len(targets))
	for target := range targets {
		result = append(result, target)
	}
	sort.Strings(result)
	return result
}

func duplicateForTarget(target string, byNode map[string][]Snapshot) (DuplicateStatus, bool) {
	nodes := make([]string, 0, len(byNode))
	counts := make(map[string]int, len(byNode))
	creationTimes := make(map[string]map[int64]struct{}, len(byNode))
	for node, snapshots := range byNode {
		if len(snapshots) < 2 {
			continue
		}
		nodes = append(nodes, node)
		counts[node] = len(snapshots)
		creationTimes[node] = make(map[int64]struct{})
		for _, item := range snapshots {
			creationTimes[node][item.Metadata.VolumeCreated] = struct{}{}
		}
	}
	if len(nodes) < 2 {
		return DuplicateStatus{}, false
	}
	sort.Strings(nodes)
	differentCreated := false
	for i := 0; i < len(nodes) && !differentCreated; i++ {
		for j := i + 1; j < len(nodes) && !differentCreated; j++ {
			for createdI := range creationTimes[nodes[i]] {
				for createdJ := range creationTimes[nodes[j]] {
					if createdI != createdJ {
						differentCreated = true
						break
					}
				}
			}
		}
	}
	if !differentCreated {
		return DuplicateStatus{}, false
	}
	return DuplicateStatus{Target: target, Nodes: nodes, SnapshotCounts: counts}, true
}

func resticDuration(duration time.Duration) string {
	if duration%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(duration/(24*time.Hour)), 10) + "d"
	}
	hours := int64((duration + time.Hour - 1) / time.Hour)
	if hours < 1 {
		hours = 1
	}
	return strconv.FormatInt(hours, 10) + "h"
}
