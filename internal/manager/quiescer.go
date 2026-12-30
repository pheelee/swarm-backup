package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/pheelee/swarm-backup/internal/dockermanager"
)

const (
	defaultScaleDownTimeout = 5 * time.Minute
	defaultTaskPollInterval = time.Second
	defaultRecoveryInterval = time.Minute
	quiesceRecordPrefix     = "swarm-backup.quiesce."
)

var ErrOwnedService = errors.New("refusing to quiesce swarm-backup service")
var ErrServiceNoLongerConsumesTarget = errors.New("consuming service changed before quiesce")

type QuiesceAlertFunc func(context.Context, string, string, string, error)

type QuiescerConfig struct {
	Client           dockermanager.ManagerClient
	Leases           *LeaseManager
	ScaleDownTimeout time.Duration
	PollInterval     time.Duration
	RecoveryInterval time.Duration
	Now              func() time.Time
	Alert            QuiesceAlertFunc
}

type Quiescer struct {
	client           dockermanager.ManagerClient
	leases           *LeaseManager
	scaleDownTimeout time.Duration
	pollInterval     time.Duration
	recoveryInterval time.Duration
	now              func() time.Time
	alert            QuiesceAlertFunc
	mu               sync.Mutex
}

func NewQuiescer(config QuiescerConfig) (*Quiescer, error) {
	if config.Client == nil || config.Leases == nil {
		return nil, errors.New("quiesce manager client and lease manager are required")
	}
	if config.ScaleDownTimeout <= 0 {
		config.ScaleDownTimeout = defaultScaleDownTimeout
	}
	if config.PollInterval <= 0 {
		config.PollInterval = defaultTaskPollInterval
	}
	if config.RecoveryInterval <= 0 {
		config.RecoveryInterval = defaultRecoveryInterval
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &Quiescer{
		client: config.Client, leases: config.Leases,
		scaleDownTimeout: config.ScaleDownTimeout, pollInterval: config.PollInterval,
		recoveryInterval: config.RecoveryInterval,
		now:              config.Now, alert: config.Alert,
	}, nil
}

func (q *Quiescer) Quiesce(ctx context.Context, request QuiesceRequest) (Lease, error) {
	if err := request.Validate(); err != nil {
		return Lease{}, err
	}
	q.mu.Lock()
	if _, err := q.client.NodeInspect(ctx, request.NodeID); err != nil {
		q.mu.Unlock()
		return Lease{}, fmt.Errorf("inspect quiesce node %q: %w", request.NodeID, err)
	}
	services, err := q.client.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		q.mu.Unlock()
		return Lease{}, fmt.Errorf("list services for quiesce: %w", err)
	}
	volumeName := strings.TrimPrefix(request.Target, "volume:")
	for _, service := range services {
		if isBackupService(service) && consumesVolume(service, volumeName) {
			container := service.Spec.TaskTemplate.ContainerSpec
			if request.Purpose == "restore" && service.Spec.Labels[swarmBackupComponentLabel] == "job" &&
				container != nil && container.Labels[swarmBackupComponentLabel] == "job" {
				continue
			}
			q.mu.Unlock()
			return Lease{}, fmt.Errorf("%w %s", ErrOwnedService, service.ID)
		}
	}
	consumers := FindConsumingServices(services, volumeName)
	lease, err := q.leases.Acquire(request.Target, request.NodeID, request.Purpose, request.RequestID)
	if err != nil {
		q.mu.Unlock()
		return Lease{}, err
	}
	serviceIDs := make([]string, 0, len(consumers))
	for _, service := range consumers {
		if service.ID == "" {
			_ = q.leases.Release(lease.ID)
			q.mu.Unlock()
			return Lease{}, errors.New("consuming service has no ID")
		}
		serviceIDs = append(serviceIDs, service.ID)
	}
	newlyReferenced, err := q.leases.AttachServices(lease.ID, serviceIDs)
	if err != nil {
		_ = q.leases.Release(lease.ID)
		q.mu.Unlock()
		return Lease{}, err
	}
	for _, id := range newlyReferenced {
		if err := q.quiesceService(ctx, id, request, lease.ID); err != nil {
			q.rollbackLease(ctx, lease.ID, request.Target, request.NodeID)
			q.mu.Unlock()
			q.notify(ctx, "quiesce", request.Target, request.NodeID, err)
			return Lease{}, err
		}
	}
	q.mu.Unlock()

	waitCtx, cancel := context.WithTimeout(ctx, q.scaleDownTimeout)
	defer cancel()
	renewDone, renewErr := q.renewDuringQuiesce(waitCtx, lease.ID, cancel)
	for _, id := range serviceIDs {
		if err := q.waitForServiceTasks(waitCtx, id, request.NodeID); err != nil {
			renewDone()
			q.mu.Lock()
			q.rollbackLease(ctx, lease.ID, request.Target, request.NodeID)
			q.mu.Unlock()
			q.notify(ctx, "quiesce", request.Target, request.NodeID, err)
			return Lease{}, fmt.Errorf("wait for service %s to stop: %w", id, err)
		}
	}
	renewDone()
	select {
	case err := <-renewErr:
		q.mu.Lock()
		q.rollbackLease(ctx, lease.ID, request.Target, request.NodeID)
		q.mu.Unlock()
		q.notify(ctx, "quiesce", request.Target, request.NodeID, err)
		return Lease{}, err
	default:
	}
	if err := ctx.Err(); err != nil {
		q.mu.Lock()
		q.rollbackLease(ctx, lease.ID, request.Target, request.NodeID)
		q.mu.Unlock()
		q.notify(ctx, "quiesce", request.Target, request.NodeID, err)
		return Lease{}, err
	}
	lease, err = q.leases.Renew(lease.ID)
	if err != nil {
		q.mu.Lock()
		q.rollbackLease(ctx, lease.ID, request.Target, request.NodeID)
		q.mu.Unlock()
		return Lease{}, err
	}
	lease.Services = serviceIDs
	return lease, nil
}

type QuiesceServiceImpact struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Action string `json:"action"`
}

type QuiescePreview struct {
	Target   string                 `json:"target"`
	NodeID   string                 `json:"node_id"`
	Purpose  string                 `json:"purpose"`
	Services []QuiesceServiceImpact `json:"services"`
}

func (q *Quiescer) Preview(ctx context.Context, request QuiesceRequest) (QuiescePreview, error) {
	if err := request.Validate(); err != nil {
		return QuiescePreview{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, err := q.client.NodeInspect(ctx, request.NodeID); err != nil {
		return QuiescePreview{}, fmt.Errorf("inspect quiesce node %q: %w", request.NodeID, err)
	}
	if err := q.leases.CheckAvailable(request.Target); err != nil {
		return QuiescePreview{}, err
	}
	services, err := q.client.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return QuiescePreview{}, fmt.Errorf("list services for quiesce preview: %w", err)
	}
	volumeName := strings.TrimPrefix(request.Target, "volume:")
	for _, service := range services {
		if isBackupService(service) && consumesVolume(service, volumeName) {
			return QuiescePreview{}, fmt.Errorf("%w %s", ErrOwnedService, service.ID)
		}
	}
	preview := QuiescePreview{Target: request.Target, NodeID: request.NodeID, Purpose: request.Purpose, Services: make([]QuiesceServiceImpact, 0)}
	for _, service := range FindConsumingServices(services, volumeName) {
		if hasQuiesceRecord(service.Spec.Labels) {
			return QuiescePreview{}, fmt.Errorf("service %s already carries quiesce state; recovery is required", service.ID)
		}
		record, _, err := makeQuiesceChange(service, request)
		if err != nil {
			return QuiescePreview{}, err
		}
		if record.Kind == "" {
			continue
		}
		name := service.Spec.Name
		if name == "" {
			name = service.ID
		}
		impact := QuiesceServiceImpact{ID: service.ID, Name: name}
		switch record.Kind {
		case "replicas":
			impact.Action = fmt.Sprintf("scale replicated service from %d replicas to 0", *record.Prev)
		case "constraint":
			impact.Action = "add placement constraint " + record.Added
		}
		preview.Services = append(preview.Services, impact)
	}
	sort.Slice(preview.Services, func(i, j int) bool { return preview.Services[i].ID < preview.Services[j].ID })
	return preview, nil
}

func (q *Quiescer) InspectLease(leaseID string) (Lease, error) {
	return q.leases.Lookup(leaseID)
}

func (q *Quiescer) Renew(leaseID string) (Lease, error) {
	return q.leases.Renew(leaseID)
}

func (q *Quiescer) Release(ctx context.Context, leaseID string, result string) error {
	return q.ReleaseWithMessage(ctx, leaseID, result, "")
}

func (q *Quiescer) ReleaseWithMessage(ctx context.Context, leaseID, result, message string) error {
	if result != "ok" && result != "failed" {
		return errors.New("lease result must be ok or failed")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	released := q.leases.Release(leaseID)
	if released.AlreadyReleased {
		return nil
	}
	var operationErr error
	if result == "failed" {
		if message == "" {
			message = "leased operation failed"
		}
		operationErr = errors.New(message)
	}
	var restoreErrs []error
	for _, serviceID := range released.RestoreServices {
		restoreCtx, cancel := recoveryContext(ctx)
		err := q.restoreService(restoreCtx, serviceID)
		if err != nil {
			restoreErrs = append(restoreErrs, err)
			q.notify(restoreCtx, "quiesce undo", released.Lease.Target, released.Lease.NodeID, err)
		}
		cancel()
	}
	if operationErr != nil {
		action := "backup failed"
		switch released.Lease.Purpose {
		case "restore":
			action = "restore failed"
		case "relabel":
			action = "relabel failed"
		}
		q.notify(ctx, action, released.Lease.Target, released.Lease.NodeID, operationErr)
	}
	return errors.Join(restoreErrs...)
}

func (q *Quiescer) ActiveLeases() []Lease {
	return q.leases.ActiveLeases()
}

func (q *Quiescer) Recover(ctx context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.recoverLocked(ctx)
}

func (q *Quiescer) recoverLocked(ctx context.Context) error {
	services, err := q.client.ServiceList(ctx, swarm.ServiceListOptions{})
	if err != nil {
		return fmt.Errorf("list services for quiesce recovery: %w", err)
	}
	var restoreErrs []error
	for _, service := range services {
		if !hasQuiesceRecord(service.Spec.Labels) || q.leases.HasServiceLease(service.ID) {
			continue
		}
		if err := q.restoreService(ctx, service.ID); err != nil {
			restoreErrs = append(restoreErrs, err)
			q.notify(ctx, "recovery sweep", firstQuiesceTarget(service.Spec.Labels), "", err)
		}
	}
	return errors.Join(restoreErrs...)
}

func (q *Quiescer) Sweep(ctx context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, expired := range q.leases.Expire() {
		q.notify(ctx, "lease expiry", expired.Lease.Target, expired.Lease.NodeID, ErrLeaseExpired)
	}
	return q.recoverLocked(ctx)
}

func (q *Quiescer) renewDuringQuiesce(
	ctx context.Context,
	leaseID string,
	cancel context.CancelFunc,
) (func(), <-chan error) {
	done := make(chan struct{})
	errs := make(chan error, 1)
	interval := q.leases.TTL() / 3
	if interval <= 0 {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := q.leases.Renew(leaseID); err != nil {
					errs <- fmt.Errorf("renew lease while waiting for quiesce: %w", err)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() { close(done) })
	}
	return stop, errs
}

func (q *Quiescer) rollbackLease(ctx context.Context, leaseID, target, nodeID string) {
	released := q.leases.Release(leaseID)
	if released.AlreadyReleased {
		return
	}
	restoreCtx, cancel := recoveryContext(ctx)
	defer cancel()
	for _, serviceID := range released.RestoreServices {
		if err := q.restoreService(restoreCtx, serviceID); err != nil {
			q.notify(restoreCtx, "quiesce rollback", target, nodeID, err)
		}
	}
}

func recoveryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func (q *Quiescer) RunRecovery(ctx context.Context) error {
	if err := q.Sweep(ctx); err != nil {
		q.notify(ctx, "recovery sweep", "", "", err)
	}
	ticker := time.NewTicker(q.recoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := q.Sweep(ctx); err != nil {
				q.notify(ctx, "recovery sweep", "", "", err)
			}
		}
	}
}

func (q *Quiescer) quiesceService(ctx context.Context, id string, request QuiesceRequest, leaseID string) error {
	service, err := q.client.ServiceInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("inspect service %s before quiesce: %w", id, err)
	}
	if isBackupService(service) {
		return fmt.Errorf("%w %s", ErrOwnedService, id)
	}
	if !consumesVolume(service, strings.TrimPrefix(request.Target, "volume:")) {
		return fmt.Errorf("%w: %s", ErrServiceNoLongerConsumesTarget, id)
	}
	if hasQuiesceRecord(service.Spec.Labels) {
		return fmt.Errorf("service %s already carries quiesce state; recovery is required", id)
	}
	record, patch, err := makeQuiesceChange(service, request)
	if err != nil {
		return err
	}
	if record.Kind == "" {
		return nil
	}
	record.OriginalSpecHash, err = quiesceSpecHash(service.Spec)
	if err != nil {
		return err
	}
	quiescedSpec, err := dockermanager.ApplyPatch(service.Spec, patch)
	if err != nil {
		return err
	}
	record.QuiescedSpecHash, err = quiesceSpecHash(quiescedSpec)
	if err != nil {
		return err
	}
	record.At = q.now()
	label, err := QuiesceLabel(leaseID)
	if err != nil {
		return err
	}
	encoded, err := EncodeQuiesceRecord(record)
	if err != nil {
		return err
	}
	patch.SetLabels = map[string]string{label: encoded}
	expectedSpec, err := dockermanager.ApplyPatch(service.Spec, patch)
	if err != nil {
		return err
	}
	expectedJSON, err := json.Marshal(expectedSpec)
	if err != nil {
		return fmt.Errorf("encode service specification before quiesce: %w", err)
	}
	if err := q.updateService(ctx, service, patch); err != nil {
		return fmt.Errorf("quiesce service %s: %w", id, err)
	}
	if err := afterQuiesceRecord(ctx, id); err != nil {
		return err
	}
	service, err = q.client.ServiceInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("inspect service %s after recording quiesce state: %w", id, err)
	}
	actualJSON, err := json.Marshal(service.Spec)
	if err != nil {
		return fmt.Errorf("encode service specification after recording quiesce: %w", err)
	}
	if !bytes.Equal(expectedJSON, actualJSON) {
		return fmt.Errorf("service %s changed after its quiesce record was written", id)
	}
	return nil
}

func (q *Quiescer) updateService(ctx context.Context, service swarm.Service, patch dockermanager.ServicePatch) error {
	before, err := json.Marshal(service.Spec)
	if err != nil {
		return err
	}
	planned, err := dockermanager.ApplyPatch(service.Spec, patch)
	if err != nil {
		return err
	}
	after, err := json.Marshal(planned)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		_, updateErr := q.client.ServiceUpdate(ctx, service.ID, service.Version.Index, patch)
		if updateErr == nil {
			return nil
		}
		current, err := q.client.ServiceInspect(ctx, service.ID)
		if err != nil {
			return errors.Join(updateErr, err)
		}
		actual, err := json.Marshal(current.Spec)
		if err != nil {
			return errors.Join(updateErr, err)
		}
		if bytes.Equal(actual, after) {
			return nil
		}
		if !bytes.Equal(actual, before) {
			return fmt.Errorf("service %s changed during quiesce update: %w", service.ID, updateErr)
		}
		if !errors.Is(updateErr, dockermanager.ErrServiceVersionConflict) || attempt == 4 {
			return updateErr
		}
		service = current
		timer := time.NewTimer(100 * time.Millisecond << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func makeQuiesceChange(service swarm.Service, request QuiesceRequest) (QuiesceRecord, dockermanager.ServicePatch, error) {
	record := QuiesceRecord{Target: request.Target}
	if service.Spec.Mode.Replicated != nil {
		replicas := uint64(1)
		if service.Spec.Mode.Replicated.Replicas != nil {
			replicas = *service.Spec.Mode.Replicated.Replicas
		}
		if replicas == 0 {
			return QuiesceRecord{}, dockermanager.ServicePatch{}, nil
		}
		record.Kind, record.Prev = "replicas", &replicas
		zero := uint64(0)
		return record, dockermanager.ServicePatch{Replicas: &zero}, nil
	}
	if service.Spec.Mode.Global != nil {
		added := "node.id!=" + request.NodeID
		constraints := []string(nil)
		if service.Spec.TaskTemplate.Placement != nil {
			constraints = append(constraints, service.Spec.TaskTemplate.Placement.Constraints...)
		}
		for _, constraint := range constraints {
			if constraint == added {
				return QuiesceRecord{}, dockermanager.ServicePatch{}, nil
			}
		}
		record.Kind, record.Added = "constraint", added
		constraints = append(constraints, added)
		return record, dockermanager.ServicePatch{PlacementConstraints: &constraints}, nil
	}
	return QuiesceRecord{}, dockermanager.ServicePatch{}, fmt.Errorf("service %s has an unsupported mode", service.ID)
}

func (q *Quiescer) waitForServiceTasks(ctx context.Context, serviceID, nodeID string) error {
	ticker := time.NewTicker(q.pollInterval)
	defer ticker.Stop()
	for {
		tasks, err := q.client.TaskList(ctx, swarm.TaskListOptions{
			Filters: filtersForService(serviceID),
		})
		if err != nil {
			return fmt.Errorf("list tasks for service %s: %w", serviceID, err)
		}
		stopped := true
		for _, task := range tasks {
			if task.NodeID != nodeID {
				continue
			}
			if task.DesiredState == swarm.TaskStateRunning || !terminalTaskState(task.Status.State) {
				stopped = false
				break
			}
		}
		if stopped {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func filtersForService(serviceID string) filters.Args {
	return filters.NewArgs(filters.Arg("service", serviceID))
}

func terminalTaskState(state swarm.TaskState) bool {
	switch state {
	case swarm.TaskStateComplete, swarm.TaskStateShutdown, swarm.TaskStateFailed,
		swarm.TaskStateRejected, swarm.TaskStateRemove, swarm.TaskStateOrphaned:
		return true
	default:
		return false
	}
}

func (q *Quiescer) restoreService(ctx context.Context, id string) error {
	service, err := q.client.ServiceInspect(ctx, id)
	if err != nil {
		return fmt.Errorf("inspect service %s for quiesce undo: %w", id, err)
	}
	records := make(map[string]QuiesceRecord)
	var removeLabels []string
	for key, value := range service.Spec.Labels {
		if !strings.HasPrefix(key, quiesceRecordPrefix) || key == QuiesceVersionLabel {
			continue
		}
		record, err := DecodeQuiesceRecord(value)
		if err != nil {
			return fmt.Errorf("decode quiesce record on service %s: %w", id, err)
		}
		records[key] = record
		removeLabels = append(removeLabels, key)
	}
	if len(records) == 0 {
		return nil
	}
	if isBackupService(service) {
		return fmt.Errorf("refusing to undo quiesce state on swarm-backup service %s", id)
	}
	if len(records) != 1 {
		return fmt.Errorf("service %s has multiple quiesce records; refusing ambiguous undo", id)
	}
	var record QuiesceRecord
	for _, record = range records {
	}
	if record.OriginalSpecHash != "" {
		hash, err := quiesceSpecHash(service.Spec)
		if err != nil {
			return err
		}
		if hash == record.OriginalSpecHash {
			return q.removeQuiesceLabels(ctx, service, id, removeLabels)
		}
		if hash != record.QuiescedSpecHash {
			removeErr := q.removeQuiesceLabels(ctx, service, id, removeLabels)
			return errors.Join(fmt.Errorf("service %s changed outside quiesce; left its state untouched", id), removeErr)
		}
	} else {
		// Old manager versions recorded a service version instead of spec hashes.
		version, versionErr := DecodeQuiesceVersion(service.Spec.Labels[QuiesceVersionLabel])
		if versionErr != nil || version != service.Version.Index {
			removeErr := q.removeQuiesceLabels(ctx, service, id, removeLabels)
			return errors.Join(fmt.Errorf("service %s changed outside quiesce; left its state untouched", id), removeErr)
		}
	}
	patch := dockermanager.ServicePatch{RemoveLabels: append(removeLabels, QuiesceVersionLabel)}
	switch record.Kind {
	case "replicas":
		if service.Spec.Mode.Replicated == nil || record.Prev == nil ||
			service.Spec.Mode.Replicated.Replicas == nil || *service.Spec.Mode.Replicated.Replicas != 0 {
			removeErr := q.removeQuiesceLabels(ctx, service, id, removeLabels)
			return errors.Join(fmt.Errorf("service %s replica state drifted; left it untouched", id), removeErr)
		}
		replicas := *record.Prev
		patch.Replicas = &replicas
	case "constraint":
		if service.Spec.TaskTemplate.Placement == nil {
			removeErr := q.removeQuiesceLabels(ctx, service, id, removeLabels)
			return errors.Join(fmt.Errorf("service %s placement state drifted; left it untouched", id), removeErr)
		}
		constraints := append([]string(nil), service.Spec.TaskTemplate.Placement.Constraints...)
		found := false
		filtered := constraints[:0]
		for _, constraint := range constraints {
			if constraint == record.Added && !found {
				found = true
				continue
			}
			filtered = append(filtered, constraint)
		}
		if !found {
			removeErr := q.removeQuiesceLabels(ctx, service, id, removeLabels)
			return errors.Join(fmt.Errorf("service %s quiesce constraint is missing; left it untouched", id), removeErr)
		}
		patch.PlacementConstraints = &filtered
	default:
		return fmt.Errorf("service %s has unknown quiesce record kind %q", id, record.Kind)
	}
	if err := q.updateService(ctx, service, patch); err != nil {
		return fmt.Errorf("restore service %s after quiesce: %w", id, err)
	}
	return nil
}

func (q *Quiescer) removeQuiesceLabels(
	ctx context.Context,
	service swarm.Service,
	id string,
	removeLabels []string,
) error {
	removeLabels = append(removeLabels, QuiesceVersionLabel)
	if err := q.updateService(ctx, service,
		dockermanager.ServicePatch{RemoveLabels: removeLabels}); err != nil {
		return fmt.Errorf("remove quiesce labels from service %s: %w", id, err)
	}
	return nil
}

func (q *Quiescer) notify(ctx context.Context, action, target, nodeID string, err error) {
	if q.alert != nil {
		notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		q.alert(notifyCtx, action, target, nodeID, err)
	}
}

func hasQuiesceRecord(labels map[string]string) bool {
	for key := range labels {
		if strings.HasPrefix(key, quiesceRecordPrefix) && key != QuiesceVersionLabel {
			return true
		}
	}
	return false
}

func firstQuiesceTarget(labels map[string]string) string {
	for key, value := range labels {
		if strings.HasPrefix(key, quiesceRecordPrefix) && key != QuiesceVersionLabel {
			record, err := DecodeQuiesceRecord(value)
			if err == nil {
				return record.Target
			}
		}
	}
	return ""
}

func isBackupService(service swarm.Service) bool {
	if hasBackupComponent(service.Spec.Labels) {
		return true
	}
	return service.Spec.TaskTemplate.ContainerSpec != nil &&
		hasBackupComponent(service.Spec.TaskTemplate.ContainerSpec.Labels)
}

func consumesVolume(service swarm.Service, volumeName string) bool {
	container := service.Spec.TaskTemplate.ContainerSpec
	if container == nil {
		return false
	}
	for _, serviceMount := range container.Mounts {
		if serviceMount.Type == mount.TypeVolume && serviceMount.Source == volumeName {
			return true
		}
	}
	return false
}
