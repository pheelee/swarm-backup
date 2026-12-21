package alerts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/containrrr/shoutrrr"
	"github.com/containrrr/shoutrrr/pkg/router"
	"github.com/containrrr/shoutrrr/pkg/types"
	"github.com/pheelee/swarm-backup/internal/failure"
	"github.com/pheelee/swarm-backup/internal/logging"
	"github.com/pheelee/swarm-backup/internal/resilience"
)

type Event string

const (
	BackupFailed         Event = "backup_failed"
	StopTargetSkipped    Event = "stop_target_skipped"
	TargetSkippedInvalid Event = "target_skipped_invalid"
	PruneFailed          Event = "prune_failed"
	CheckFailed          Event = "check_failed"
	RestoreFailed        Event = "restore_failed"
	QuiesceFailed        Event = "quiesce_failed"
	QuiesceUndoFailed    Event = "quiesce_undo_failed"
	RecoverySweepFailed  Event = "recovery_sweep_failed"
	TargetStale          Event = "target_stale"
	TargetDuplicate      Event = "target_duplicate"
)

type Alert struct {
	Event      Event
	Target     string
	Node       string
	ErrorClass failure.Class
	Message    string
}

type Config struct {
	DeliveryURL string
	Timeout     time.Duration
	RetryPolicy resilience.Policy
	Logger      *logging.Logger
	Redact      func(string) string
}

type sender interface {
	Send(context.Context, string, *types.Params) error
}

type Client struct {
	retryPolicy resilience.Policy
	logger      *logging.Logger
	redact      func(string) string
	sender      sender
}

var serverFailureStatus = regexp.MustCompile(`status code 5[0-9][0-9]`)

func New(config Config) (*Client, error) {
	if config.DeliveryURL == "" {
		return nil, errors.New("shoutrrr delivery URL is required")
	}
	if config.Timeout <= 0 {
		return nil, errors.New("alert timeout must be positive")
	}
	if err := config.RetryPolicy.Validate(); err != nil {
		return nil, fmt.Errorf("alert retry policy: %w", err)
	}
	if config.Logger == nil {
		return nil, errors.New("alert logger is required")
	}
	redact := config.Redact
	if redact == nil {
		url := config.DeliveryURL
		redact = func(value string) string {
			return strings.ReplaceAll(value, url, "[REDACTED]")
		}
	}
	service, err := shoutrrr.CreateSender(config.DeliveryURL)
	if err != nil {
		return nil, errors.New(redact(err.Error()))
	}
	service.Timeout = config.Timeout
	return &Client{
		retryPolicy: config.RetryPolicy,
		logger:      config.Logger,
		redact:      redact,
		sender:      shoutrrrSender{router: service},
	}, nil
}

func (c *Client) Notify(ctx context.Context, alert Alert) error {
	if c == nil || c.sender == nil || c.logger == nil || c.redact == nil {
		return errors.New("alert client is nil")
	}
	alert.Event = Event(c.redact(string(alert.Event)))
	alert.Target = c.redact(alert.Target)
	alert.Node = c.redact(alert.Node)
	alert.ErrorClass = failure.Class(c.redact(string(alert.ErrorClass)))
	alert.Message = c.redact(alert.Message)
	message, err := Format(alert)
	if err != nil {
		return err
	}
	err = resilience.Retry(ctx, c.retryPolicy, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		deliveryErr := c.sender.Send(ctx, message, nil)
		if deliveryErr == nil {
			return nil
		}
		safeErr := errors.New(c.redact(deliveryErr.Error()))
		if isTransientDeliveryError(deliveryErr) {
			return failure.MarkTransient(safeErr)
		}
		return safeErr
	})
	if err != nil {
		fields := []logging.Field{
			logging.F("event", alert.Event),
			logging.F("error_class", failure.Classify(err)),
			logging.F("error", c.redact(err.Error())),
		}
		if alert.Target != "" {
			fields = append(fields, logging.F("target", alert.Target))
		}
		if alert.Node != "" {
			fields = append(fields, logging.F("node", alert.Node))
		}
		_ = c.logger.Error("alert delivery failed", fields...)
	}
	return nil
}

func Format(alert Alert) (string, error) {
	heading, ok := alertHeading(alert.Event)
	if !ok {
		return "", fmt.Errorf("unsupported failure alert event %q", alert.Event)
	}
	if alert.ErrorClass != "" && alert.ErrorClass != failure.Transient && alert.ErrorClass != failure.Permanent {
		return "", fmt.Errorf("unsupported alert error class %q", alert.ErrorClass)
	}
	if alert.ErrorClass == "" {
		return "", errors.New("alert error class is required")
	}

	var result strings.Builder
	result.WriteString(heading)
	multiTargetBackup := alert.Event == BackupFailed && alert.Target == "multiple" && alert.Message != ""
	if multiTargetBackup {
		if alert.Node != "" {
			fmt.Fprintf(&result, "\n🖥️ Node: %s", alertLine(alert.Node))
		}
	} else {
		if alert.Target != "" {
			fmt.Fprintf(&result, "\n📦 Target: %s", alertLine(alert.Target))
		}
		if alert.Node != "" {
			fmt.Fprintf(&result, "\n🖥️ Node: %s", alertLine(alert.Node))
		}
	}
	fmt.Fprintf(&result, "\n⚠️ Error class: %s", alert.ErrorClass)
	if multiTargetBackup {
		result.WriteString("\n📋 Failed targets:")
		for _, item := range strings.Split(alert.Message, "\n") {
			if item = alertLine(item); item != "" {
				fmt.Fprintf(&result, "\n• %s", item)
			}
		}
	} else if alert.Message != "" {
		fmt.Fprintf(&result, "\n💬 Details: %s", alertLine(alert.Message))
	}
	return result.String(), nil
}

func alertHeading(event Event) (string, bool) {
	switch event {
	case BackupFailed:
		return "🚨 Backup failed", true
	case StopTargetSkipped:
		return "⏭️ Backup skipped (stop consistency)", true
	case TargetSkippedInvalid:
		return "⚠️ Invalid target skipped", true
	case PruneFailed:
		return "🧹 Prune failed", true
	case CheckFailed:
		return "🔍 Repository check failed", true
	case RestoreFailed:
		return "♻️ Restore failed", true
	case QuiesceFailed:
		return "⏸️ Service quiesce failed", true
	case QuiesceUndoFailed:
		return "🔄 Service resume failed", true
	case RecoverySweepFailed:
		return "🛠️ Recovery sweep failed", true
	case TargetStale:
		return "⏳ Backup is stale", true
	case TargetDuplicate:
		return "⚠️ Duplicate active copies detected", true
	default:
		return "", false
	}
}

func alertLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func isTransientDeliveryError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, status := range []string{"status code 408", "status code 425", "status code 429"} {
		if strings.Contains(message, status) {
			return true
		}
	}
	if serverFailureStatus.MatchString(message) {
		return true
	}
	for _, fragment := range []string{
		"connection refused", "connection reset", "network is unreachable",
		"no such host", "i/o timeout", "temporary failure",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

type shoutrrrSender struct {
	router *router.ServiceRouter
}

func (s shoutrrrSender) Send(ctx context.Context, message string, params *types.Params) error {
	result := make(chan error, 1)
	go func() {
		result <- errors.Join(s.router.Send(message, params)...)
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
