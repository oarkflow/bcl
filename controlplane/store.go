// Package controlplane provides optional release governance and promotion
// operations for BCL. It is intentionally separate from the core evaluator.
package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/oarkflow/bcl"
)

var (
	ErrNotFound = errors.New("control plane record not found")
	ErrConflict = errors.New("control plane state conflict")
)

type Release struct {
	ID                string                   `json:"id"`
	Project           string                   `json:"project"`
	Digest            string                   `json:"digest"`
	State             string                   `json:"state"`
	Bundle            *bcl.SignedReleaseBundle `json:"-"`
	SubmittedBy       string                   `json:"submitted_by"`
	SubmittedAt       time.Time                `json:"submitted_at"`
	PreviousReleaseID string                   `json:"previous_release_id,omitempty"`
}

type Approval struct {
	ReleaseID string    `json:"release_id"`
	Actor     string    `json:"actor"`
	Comment   string    `json:"comment,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type Channel struct {
	Name              string    `json:"name"`
	ActiveRelease     string    `json:"active_release,omitempty"`
	PreviousReleaseID string    `json:"previous_release_id,omitempty"`
	CanaryRelease     string    `json:"canary_release,omitempty"`
	CanaryPercent     int       `json:"canary_percent,omitempty"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type AuditEvent struct {
	ID        int64          `json:"id,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	Actor     string         `json:"actor"`
	Action    string         `json:"action"`
	ReleaseID string         `json:"release_id,omitempty"`
	Channel   string         `json:"channel,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

type ReleaseUpdate struct {
	State             string
	PreviousReleaseID string
}

// Store is the persistence boundary for self-hosted and managed deployments.
// Implementations must make CommitTransition atomic with its audit event.
type Store interface {
	CreateRelease(context.Context, Release, AuditEvent) error
	GetRelease(context.Context, string) (Release, error)
	ListReleases(context.Context) ([]Release, error)
	AddApproval(context.Context, Approval, AuditEvent) error
	ListApprovals(context.Context, string) ([]Approval, error)
	GetChannel(context.Context, string) (Channel, error)
	SetCanary(context.Context, string, Channel, AuditEvent) error
	CommitTransition(context.Context, string, Channel, map[string]ReleaseUpdate, AuditEvent) error
	AppendAudit(context.Context, AuditEvent) error
	ListAudit(context.Context, int) ([]AuditEvent, error)
}

// MemoryStore is useful for local/self-hosted single-process deployments and
// tests. Hosted deployments can use PostgresStore or implement Store directly.
type MemoryStore struct {
	mu        sync.RWMutex
	releases  map[string]Release
	approvals map[string][]Approval
	channels  map[string]Channel
	audit     []AuditEvent
	nextAudit int64
}

var _ Store = (*MemoryStore)(nil)

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{releases: map[string]Release{}, approvals: map[string][]Approval{}, channels: map[string]Channel{}}
}

func (s *MemoryStore) CreateRelease(ctx context.Context, r Release, event AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.releases[r.ID]; ok {
		return ErrConflict
	}
	s.releases[r.ID] = cloneRelease(r)
	s.appendAuditLocked(event)
	return nil
}
func (s *MemoryStore) GetRelease(ctx context.Context, id string) (Release, error) {
	if err := ctx.Err(); err != nil {
		return Release{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.releases[id]
	if !ok {
		return Release{}, ErrNotFound
	}
	return cloneRelease(r), nil
}
func (s *MemoryStore) ListReleases(ctx context.Context) ([]Release, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Release, 0, len(s.releases))
	for _, r := range s.releases {
		r.Bundle = nil
		out = append(out, cloneRelease(r))
	}
	return out, nil
}
func (s *MemoryStore) AddApproval(ctx context.Context, a Approval, event AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.releases[a.ReleaseID]; !ok {
		return ErrNotFound
	}
	state := s.releases[a.ReleaseID].State
	if state != "candidate" && state != "approved" {
		return ErrConflict
	}
	for _, old := range s.approvals[a.ReleaseID] {
		if old.Actor == a.Actor {
			return ErrConflict
		}
	}
	s.approvals[a.ReleaseID] = append(s.approvals[a.ReleaseID], a)
	s.appendAuditLocked(event)
	return nil
}
func (s *MemoryStore) ListApprovals(ctx context.Context, id string) ([]Approval, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.releases[id]; !ok {
		return nil, ErrNotFound
	}
	return append([]Approval(nil), s.approvals[id]...), nil
}
func (s *MemoryStore) GetChannel(ctx context.Context, name string) (Channel, error) {
	if err := ctx.Err(); err != nil {
		return Channel{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.channels[name]
	if !ok {
		return Channel{Name: name}, nil
	}
	return c, nil
}
func (s *MemoryStore) SetCanary(ctx context.Context, expectedActive string, c Channel, event AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channels[c.Name].ActiveRelease != expectedActive {
		return ErrConflict
	}
	if c.CanaryRelease != "" {
		r, ok := s.releases[c.CanaryRelease]
		if !ok || r.State != "candidate" && r.State != "approved" && r.State != "active" {
			return ErrNotFound
		}
	}
	s.channels[c.Name] = c
	s.appendAuditLocked(event)
	return nil
}
func (s *MemoryStore) CommitTransition(ctx context.Context, expectedActive string, c Channel, updates map[string]ReleaseUpdate, event AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channels[c.Name].ActiveRelease != expectedActive {
		return ErrConflict
	}
	if c.ActiveRelease != "" {
		if _, ok := s.releases[c.ActiveRelease]; !ok {
			return ErrNotFound
		}
	}
	for id := range updates {
		if _, ok := s.releases[id]; !ok {
			return ErrNotFound
		}
	}
	for id, update := range updates {
		r := s.releases[id]
		state := update.State
		if state == "superseded" || state == "rolled_back" {
			for channelName, channel := range s.channels {
				if channelName != c.Name && channel.ActiveRelease == id {
					state = "active"
					break
				}
			}
		}
		if state != "" {
			r.State = state
		}
		if update.PreviousReleaseID != "" || update.State == "active" {
			r.PreviousReleaseID = update.PreviousReleaseID
		}
		s.releases[id] = r
	}
	s.channels[c.Name] = c
	s.appendAuditLocked(event)
	return nil
}
func (s *MemoryStore) AppendAudit(ctx context.Context, event AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendAuditLocked(event)
	return nil
}
func (s *MemoryStore) ListAudit(ctx context.Context, limit int) ([]AuditEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.audit) {
		limit = len(s.audit)
	}
	start := len(s.audit) - limit
	out := append([]AuditEvent(nil), s.audit[start:]...)
	for i := range out {
		out[i].Details = cloneDetails(out[i].Details)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
func (s *MemoryStore) appendAuditLocked(event AuditEvent) {
	s.nextAudit++
	event.ID = s.nextAudit
	event.Details = cloneDetails(event.Details)
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	s.audit = append(s.audit, event)
}

func cloneRelease(release Release) Release {
	release.Bundle = cloneBundle(release.Bundle)
	return release
}

func cloneBundle(bundle *bcl.SignedReleaseBundle) *bcl.SignedReleaseBundle {
	if bundle == nil {
		return nil
	}
	copyBundle := *bundle
	copyBundle.Entrypoints = append([]string(nil), bundle.Entrypoints...)
	copyBundle.Files = append([]bcl.ReleaseBundleFile(nil), bundle.Files...)
	copyBundle.PublicKey = append([]byte(nil), bundle.PublicKey...)
	copyBundle.Signature = append([]byte(nil), bundle.Signature...)
	return &copyBundle
}

func cloneDetails(details map[string]any) map[string]any {
	if details == nil {
		return nil
	}
	data, err := json.Marshal(details)
	if err != nil {
		return nil
	}
	var copied map[string]any
	if json.Unmarshal(data, &copied) != nil {
		return nil
	}
	return copied
}
