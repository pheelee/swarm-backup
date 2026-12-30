package manager

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

var (
	ErrTargetBusy      = errors.New("target already has an active lease")
	ErrLimitReached    = errors.New("concurrent lease limit reached")
	ErrLeaseNotFound   = errors.New("lease not found")
	ErrLeaseExpired    = errors.New("lease expired")
	ErrRequestConflict = errors.New("request ID was reused with different lease parameters")
)

func DefaultLeaseConfig() LeaseConfig {
	return LeaseConfig{
		TTL:           90 * time.Second,
		MaxDuration:   4 * time.Hour,
		MaxConcurrent: 2,
	}
}

type LeaseConfig struct {
	TTL           time.Duration
	MaxDuration   time.Duration
	MaxConcurrent int
	Now           func() time.Time
}

type Lease struct {
	ID        string
	Target    string
	NodeID    string
	Purpose   string
	RequestID string
	ExpiresAt time.Time
	MaxUntil  time.Time
	Services  []string
}

type ReleaseResult struct {
	Lease           Lease
	RestoreServices []string
	AlreadyReleased bool
}

type LeaseManager struct {
	mu          sync.Mutex
	ttl         time.Duration
	maxDuration time.Duration
	now         func() time.Time
	slots       chan struct{}
	leases      map[string]Lease
	requests    map[string]Lease
	byTarget    map[string]string
	serviceRefs map[string]int
}

func NewLeaseManager(config LeaseConfig) (*LeaseManager, error) {
	if config.TTL <= 0 || config.MaxDuration < config.TTL || config.MaxConcurrent < 1 {
		return nil, errors.New("lease TTL, maximum duration, and concurrency limit are invalid")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &LeaseManager{
		ttl:         config.TTL,
		maxDuration: config.MaxDuration,
		now:         config.Now,
		slots:       make(chan struct{}, config.MaxConcurrent),
		leases:      make(map[string]Lease),
		requests:    make(map[string]Lease),
		byTarget:    make(map[string]string),
		serviceRefs: make(map[string]int),
	}, nil
}

func (m *LeaseManager) Acquire(target, nodeID, purpose, requestID string) (Lease, error) {
	if target == "" || nodeID == "" || requestID == "" ||
		(purpose != "backup" && purpose != "restore" && purpose != "relabel") {
		return Lease{}, errors.New("target, node ID, valid purpose, and request ID are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for id, previous := range m.requests {
		if !previous.MaxUntil.After(now) {
			delete(m.requests, id)
		}
	}
	if previous, ok := m.requests[requestID]; ok {
		if previous.Target != target || previous.NodeID != nodeID || previous.Purpose != purpose {
			return Lease{}, ErrRequestConflict
		}
		activeLease, active := m.leases[previous.ID]
		if !active {
			return Lease{}, ErrLeaseExpired
		}
		if !activeLease.ExpiresAt.After(now) {
			return Lease{}, ErrLeaseExpired
		}
		return cloneLease(activeLease), nil
	}
	if _, busy := m.byTarget[target]; busy {
		return Lease{}, ErrTargetBusy
	}
	select {
	case m.slots <- struct{}{}:
	default:
		return Lease{}, ErrLimitReached
	}
	id, err := newLeaseID()
	if err != nil {
		<-m.slots
		return Lease{}, fmt.Errorf("generate lease ID: %w", err)
	}
	lease := Lease{
		ID:        id,
		Target:    target,
		NodeID:    nodeID,
		Purpose:   purpose,
		RequestID: requestID,
		ExpiresAt: now.Add(m.ttl),
		MaxUntil:  now.Add(m.maxDuration),
	}
	m.leases[id] = lease
	m.requests[requestID] = lease
	m.byTarget[target] = id
	return cloneLease(lease), nil
}

func (m *LeaseManager) Lookup(id string) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	if !lease.ExpiresAt.After(m.now()) || !lease.MaxUntil.After(m.now()) {
		return Lease{}, ErrLeaseExpired
	}
	return cloneLease(lease), nil
}

func (m *LeaseManager) CheckAvailable(target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.byTarget[target]; busy {
		return ErrTargetBusy
	}
	if len(m.slots) >= cap(m.slots) {
		return ErrLimitReached
	}
	return nil
}

func (m *LeaseManager) Renew(id string) (Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[id]
	if !ok {
		return Lease{}, ErrLeaseNotFound
	}
	now := m.now()
	if !lease.ExpiresAt.After(now) || !lease.MaxUntil.After(now) {
		return Lease{}, ErrLeaseExpired
	}
	expires := now.Add(m.ttl)
	if expires.After(lease.MaxUntil) {
		expires = lease.MaxUntil
	}
	lease.ExpiresAt = expires
	m.leases[id] = lease
	m.requests[lease.RequestID] = lease
	return cloneLease(lease), nil
}

func (m *LeaseManager) AttachServices(id string, serviceIDs []string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[id]
	if !ok {
		return nil, ErrLeaseNotFound
	}
	if !lease.ExpiresAt.After(m.now()) {
		return nil, ErrLeaseExpired
	}
	attached := make(map[string]struct{}, len(lease.Services))
	for _, service := range lease.Services {
		attached[service] = struct{}{}
	}
	unique := append([]string(nil), serviceIDs...)
	sort.Strings(unique)
	for _, service := range unique {
		if service == "" {
			return nil, errors.New("service ID is empty")
		}
	}
	newlyReferenced := make([]string, 0)
	for _, service := range unique {
		if _, exists := attached[service]; exists {
			continue
		}
		attached[service] = struct{}{}
		if m.serviceRefs[service] == 0 {
			newlyReferenced = append(newlyReferenced, service)
		}
		m.serviceRefs[service]++
		lease.Services = append(lease.Services, service)
	}
	sort.Strings(lease.Services)
	m.leases[id] = lease
	m.requests[lease.RequestID] = lease
	return newlyReferenced, nil
}

func (m *LeaseManager) Release(id string) ReleaseResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[id]
	if !ok {
		return ReleaseResult{AlreadyReleased: true}
	}
	return m.removeLease(lease)
}

func (m *LeaseManager) ActiveLeases() []Lease {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	result := make([]Lease, 0, len(m.leases))
	for _, lease := range m.leases {
		if lease.ExpiresAt.After(now) && lease.MaxUntil.After(now) {
			result = append(result, cloneLease(lease))
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Target != result[j].Target {
			return result[i].Target < result[j].Target
		}
		return result[i].ID < result[j].ID
	})
	return result
}

func (m *LeaseManager) Expire() []ReleaseResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var results []ReleaseResult
	for _, lease := range m.leases {
		if !lease.ExpiresAt.After(now) || !lease.MaxUntil.After(now) {
			results = append(results, m.removeLease(lease))
		}
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].Lease.ID < results[j].Lease.ID
	})
	return results
}

func (m *LeaseManager) removeLease(lease Lease) ReleaseResult {
	delete(m.leases, lease.ID)
	delete(m.byTarget, lease.Target)
	<-m.slots
	restore := make([]string, 0)
	for _, service := range lease.Services {
		if m.serviceRefs[service] <= 1 {
			delete(m.serviceRefs, service)
			restore = append(restore, service)
		} else {
			m.serviceRefs[service]--
		}
	}
	sort.Strings(restore)
	m.requests[lease.RequestID] = lease
	return ReleaseResult{Lease: cloneLease(lease), RestoreServices: restore}
}

func (m *LeaseManager) ServiceRefCount(serviceID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.serviceRefs[serviceID]
}

func (m *LeaseManager) TTL() time.Duration {
	return m.ttl
}

func (m *LeaseManager) MaxDuration() time.Duration {
	return m.maxDuration
}

func (m *LeaseManager) HasServiceLease(serviceID string) bool {
	return m.ServiceRefCount(serviceID) > 0
}

func cloneLease(lease Lease) Lease {
	lease.Services = append([]string(nil), lease.Services...)
	return lease
}

func newLeaseID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}
