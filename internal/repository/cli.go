package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/secrets"
)

var (
	ErrUsage     = errors.New("invalid repository command usage")
	ErrUnhealthy = errors.New("repository contains stale or duplicate targets")
)

func RunDirect(ctx context.Context, args []string, output io.Writer) error {
	if output == nil {
		return errors.New("repository command output is required")
	}
	if err := validateDirectArgs(args); err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := cfg.RequireRepository(); err != nil {
		return err
	}
	store, err := loadDirectSecrets()
	if err != nil {
		return err
	}
	password, err := store.Get("repository password")
	if err != nil {
		return err
	}
	err = withPasswordFile(password, func(passwordFile string) error {
		client, err := newResticClient(cfg, store, passwordFile, directEnvironment(os.Environ()))
		if err != nil {
			return err
		}
		queries := &Queries{Restic: client, StaleAfter: cfg.StaleAfter}
		return runDirectCommand(ctx, args, output, client, queries)
	})
	return store.RedactError(err)
}

func directEnvironment(environment []string) []string {
	secretNames := map[string]struct{}{
		"SB_REPO_PASSWORD":      {},
		"SB_REPO_PASSWORD_FILE": {},
		"SB_S3_ACCESS_KEY":      {},
		"SB_S3_ACCESS_KEY_FILE": {},
		"SB_S3_SECRET_KEY":      {},
		"SB_S3_SECRET_KEY_FILE": {},
	}
	filtered := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			filtered = append(filtered, entry)
			continue
		}
		if _, secret := secretNames[name]; !secret {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func validateDirectArgs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: expected init, ls, snapshots, or status", ErrUsage)
	}
	switch args[0] {
	case "init", "ls", "status":
		if len(args) != 1 {
			return fmt.Errorf("%w: %s takes no arguments", ErrUsage, args[0])
		}
	case "snapshots":
		if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
			return fmt.Errorf("%w: snapshots requires exactly one target", ErrUsage)
		}
	default:
		return fmt.Errorf("%w: unknown command %q", ErrUsage, args[0])
	}
	return nil
}

func runDirectCommand(
	ctx context.Context,
	args []string,
	output io.Writer,
	client Restic,
	queries *Queries,
) error {
	switch args[0] {
	case "init":
		if len(args) != 1 {
			return fmt.Errorf("%w: init takes no arguments", ErrUsage)
		}
		created, err := Initialize(ctx, client)
		if err != nil {
			return err
		}
		if created {
			_, err = fmt.Fprintln(output, "Repository initialized.")
		} else {
			_, err = fmt.Fprintln(output, "Repository already initialized.")
		}
		return err
	case "ls":
		if len(args) != 1 {
			return fmt.Errorf("%w: ls takes no arguments", ErrUsage)
		}
		targets, err := queries.List(ctx)
		if err != nil {
			return err
		}
		return WriteTargets(output, targets)
	case "snapshots":
		if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
			return fmt.Errorf("%w: snapshots requires exactly one target", ErrUsage)
		}
		snapshots, err := queries.Snapshots(ctx, args[1])
		if err != nil {
			return err
		}
		return WriteSnapshots(output, snapshots)
	case "status":
		if len(args) != 1 {
			return fmt.Errorf("%w: status takes no arguments", ErrUsage)
		}
		targets, err := queries.List(ctx)
		if err != nil {
			return err
		}
		if err := WriteTargets(output, targets); err != nil {
			return err
		}
		var unhealthy []string
		for _, target := range targets {
			if target.Stale || target.Duplicate {
				unhealthy = append(unhealthy, target.Target)
			}
		}
		if len(unhealthy) > 0 {
			return fmt.Errorf("%w: %s", ErrUnhealthy, strings.Join(unhealthy, ", "))
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown command %q", ErrUsage, args[0])
	}
}

func loadDirectSecrets() (*secrets.Store, error) {
	names := map[string][2]string{
		"repository password": {"SB_REPO_PASSWORD", "SB_REPO_PASSWORD_FILE"},
		"S3 access key":       {"SB_S3_ACCESS_KEY", "SB_S3_ACCESS_KEY_FILE"},
		"S3 secret key":       {"SB_S3_SECRET_KEY", "SB_S3_SECRET_KEY_FILE"},
	}
	values := make(map[string]string, len(names))
	for name, variables := range names {
		value := os.Getenv(variables[0])
		if path := os.Getenv(variables[1]); path != "" {
			data, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				return nil, fmt.Errorf("read %s file: %w", name, err)
			}
			value = strings.TrimSuffix(string(data), "\n")
			value = strings.TrimSuffix(value, "\r")
		}
		if value == "" {
			return nil, fmt.Errorf("%s is required via %s or %s",
				name, variables[0], variables[1])
		}
		values[name] = value
	}
	return secrets.New(values)
}

func withPasswordFile(password string, run func(string) error) error {
	file, err := os.CreateTemp("", "swarm-backup-restic-password-*")
	if err != nil {
		return fmt.Errorf("create temporary restic password file: %w", err)
	}
	path := file.Name()
	if _, err := file.WriteString(password); err != nil {
		closeErr := file.Close()
		return errors.Join(
			fmt.Errorf("write temporary restic password file: %w", err),
			closeErr,
			os.Remove(path),
		)
	}
	if err := file.Close(); err != nil {
		return errors.Join(fmt.Errorf("close temporary restic password file: %w", err), os.Remove(path))
	}
	runErr := run(path)
	if err := os.Remove(path); err != nil {
		return errors.Join(runErr, fmt.Errorf("remove temporary restic password file: %w", err))
	}
	return runErr
}

func WriteTargets(output io.Writer, targets []TargetInfo) error {
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "TARGET\tLAST BACKUP\tNODE\tSIZE\tSNAPSHOTS\tCONSISTENCY\tSTATUS"); err != nil {
		return err
	}
	for _, target := range targets {
		lastBackup := "-"
		if target.LastBackup != nil {
			lastBackup = target.LastBackup.UTC().Format(time.RFC3339)
		}
		var statuses []string
		if target.Stale {
			statuses = append(statuses, "stale")
		}
		if target.Duplicate {
			statuses = append(statuses, "duplicate")
		}
		if len(statuses) == 0 {
			statuses = append(statuses, "ok")
		}
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			target.Target, lastBackup, displayValue(target.Node), target.Size,
			target.SnapshotCount, displayValue(string(target.Consistency)), strings.Join(statuses, ",")); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func WriteSnapshots(output io.Writer, snapshots []SnapshotInfo) error {
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "ID\tTIME\tNODE\tKIND\tSIZE\tCONSISTENCY"); err != nil {
		return err
	}
	for _, item := range snapshots {
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%d\t%s\n",
			item.ID, item.Time.UTC().Format(time.RFC3339), displayValue(item.Node),
			item.Kind, item.Size, item.Consistency); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func displayValue(value string) string {
	if value == "" {
		return "-"
	}
	return value
}
