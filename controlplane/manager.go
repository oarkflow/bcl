package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oarkflow/bcl"
)

type ManagerOptions struct {
	TrustedKeys       []ed25519.PublicKey
	RequiredApprovals int
	ModuleFetch       *bcl.ModuleFetchOptions
	DecisionOptions   *bcl.Options
	Telemetry         Telemetry
}

type Manager struct {
	store    Store
	opts     ManagerOptions
	cacheMu  sync.RWMutex
	programs map[string]map[string]*bcl.DecisionProgram
}

// Telemetry receives privacy-preserving observations. DecisionObservation
// contains a stable input hash and trace fields, never the original input.
type Telemetry interface {
	RecordDecision(context.Context, bcl.DecisionObservation) error
}

// ActionHandler executes configured downstream effects. Actions are only
// dispatched when an application explicitly calls DispatchActions.
type ActionHandler interface {
	HandleAction(context.Context, bcl.DecisionAction, *bcl.DecisionResult) error
}

func NewManager(store Store, opts ManagerOptions) (*Manager, error) {
	if store == nil {
		return nil, errors.New("control plane store is required")
	}
	for _, key := range opts.TrustedKeys {
		if len(key) != ed25519.PublicKeySize {
			return nil, errors.New("trusted release key must be Ed25519")
		}
	}
	if opts.RequiredApprovals < 0 {
		return nil, errors.New("required approvals cannot be negative")
	}
	if opts.ModuleFetch != nil && len(opts.ModuleFetch.AllowedHosts) == 0 {
		return nil, errors.New("control plane module fetching requires an explicit host allowlist")
	}
	return &Manager{store: store, opts: opts, programs: map[string]map[string]*bcl.DecisionProgram{}}, nil
}

func (m *Manager) Submit(ctx context.Context, actor string, bundle *bcl.SignedReleaseBundle) (Release, error) {
	if actor == "" {
		return Release{}, errors.New("actor is required")
	}
	bundle = cloneBundle(bundle)
	if err := bcl.VerifySignedReleaseBundle(bundle, m.opts.TrustedKeys); err != nil {
		return Release{}, err
	}
	id := strings.TrimPrefix(bundle.Digest, "sha256:")
	now := time.Now().UTC()
	r := Release{ID: id, Project: bundle.Project, Digest: bundle.Digest, State: "candidate", Bundle: bundle, SubmittedBy: actor, SubmittedAt: now}
	event := AuditEvent{CreatedAt: now, Actor: actor, Action: "release.submit", ReleaseID: id, Details: map[string]any{"project": bundle.Project, "digest": bundle.Digest}}
	if err := m.store.CreateRelease(ctx, r, event); err != nil {
		return Release{}, err
	}
	return r, nil
}

func (m *Manager) Approve(ctx context.Context, actor, releaseID, comment string) (Approval, error) {
	if actor == "" {
		return Approval{}, errors.New("actor is required")
	}
	r, err := m.store.GetRelease(ctx, releaseID)
	if err != nil {
		return Approval{}, err
	}
	if r.SubmittedBy == actor {
		return Approval{}, errors.New("release submitter cannot approve their own release")
	}
	if r.State != "candidate" && r.State != "approved" {
		return Approval{}, fmt.Errorf("release %s in state %s cannot be approved", releaseID, r.State)
	}
	a := Approval{ReleaseID: releaseID, Actor: actor, Comment: comment, CreatedAt: time.Now().UTC()}
	event := AuditEvent{CreatedAt: a.CreatedAt, Actor: actor, Action: "release.approve", ReleaseID: releaseID, Details: map[string]any{"comment": comment}}
	if err := m.store.AddApproval(ctx, a, event); err != nil {
		return Approval{}, err
	}
	return a, nil
}

func (m *Manager) Promote(ctx context.Context, actor, releaseID, channelName string) error {
	if actor == "" || !validName(channelName) {
		return errors.New("actor and valid channel name are required")
	}
	r, err := m.store.GetRelease(ctx, releaseID)
	if err != nil {
		return err
	}
	if r.State != "candidate" && r.State != "approved" && r.State != "active" {
		return fmt.Errorf("release %s in state %s cannot be promoted", releaseID, r.State)
	}
	if err := bcl.VerifySignedReleaseBundle(r.Bundle, m.opts.TrustedKeys); err != nil {
		return fmt.Errorf("release verification failed: %w", err)
	}
	if _, err := m.compilePrograms(ctx, r); err != nil {
		return fmt.Errorf("release compilation failed: %w", err)
	}
	approvals, err := m.store.ListApprovals(ctx, releaseID)
	if err != nil {
		return err
	}
	required := m.opts.RequiredApprovals
	if required == 0 {
		required = 1
	}
	actors := map[string]bool{}
	for _, a := range approvals {
		actors[a.Actor] = true
	}
	if len(actors) < required {
		return fmt.Errorf("release requires %d distinct approval(s), has %d", required, len(actors))
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return err
	}
	if channel.ActiveRelease == releaseID {
		return ErrConflict
	}
	previousID := channel.ActiveRelease
	channel.Name = channelName
	channel.PreviousReleaseID = previousID
	channel.ActiveRelease = releaseID
	channel.CanaryRelease = ""
	channel.CanaryPercent = 0
	channel.UpdatedAt = time.Now().UTC()
	r.PreviousReleaseID = previousID
	states := map[string]ReleaseUpdate{releaseID: {State: "active", PreviousReleaseID: previousID}}
	if previousID != "" {
		states[previousID] = ReleaseUpdate{State: "superseded"}
	}
	event := AuditEvent{CreatedAt: channel.UpdatedAt, Actor: actor, Action: "release.promote", ReleaseID: releaseID, Channel: channelName, Details: map[string]any{"previous_release_id": previousID}}
	if err := m.store.CommitTransition(ctx, previousID, channel, states, event); err != nil {
		return err
	}
	return nil
}

func (m *Manager) Rollback(ctx context.Context, actor, channelName, targetID string) error {
	if actor == "" || !validName(channelName) {
		return errors.New("actor and valid channel name are required")
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return err
	}
	if channel.ActiveRelease == "" {
		return errors.New("channel has no active release to roll back")
	}
	current, err := m.store.GetRelease(ctx, channel.ActiveRelease)
	if err != nil {
		return err
	}
	if targetID == "" {
		targetID = channel.PreviousReleaseID
	}
	if targetID == "" {
		return errors.New("no previous release is available; supply a target release id")
	}
	target, err := m.store.GetRelease(ctx, targetID)
	if err != nil {
		return err
	}
	if target.ID == current.ID {
		return ErrConflict
	}
	if err := bcl.VerifySignedReleaseBundle(target.Bundle, m.opts.TrustedKeys); err != nil {
		return fmt.Errorf("rollback target verification failed: %w", err)
	}
	if _, err := m.compilePrograms(ctx, target); err != nil {
		return fmt.Errorf("rollback target compilation failed: %w", err)
	}
	channel.ActiveRelease = target.ID
	channel.PreviousReleaseID = current.ID
	channel.CanaryRelease = ""
	channel.CanaryPercent = 0
	channel.UpdatedAt = time.Now().UTC()
	if err := m.store.CommitTransition(ctx, current.ID, channel, map[string]ReleaseUpdate{current.ID: {State: "rolled_back"}, target.ID: {State: "active", PreviousReleaseID: target.PreviousReleaseID}}, AuditEvent{
		CreatedAt: channel.UpdatedAt, Actor: actor, Action: "release.rollback", ReleaseID: target.ID, Channel: channelName,
		Details: map[string]any{"rolled_back_release_id": current.ID},
	}); err != nil {
		return err
	}
	return nil
}

func (m *Manager) SetCanary(ctx context.Context, actor, channelName, releaseID string, percent int) error {
	if actor == "" || !validName(channelName) {
		return errors.New("actor and valid channel name are required")
	}
	if percent < 0 || percent > 99 {
		return errors.New("canary percent must be between 0 and 99")
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return err
	}
	if channel.ActiveRelease == "" {
		return errors.New("channel must have an active release before canary rollout")
	}
	if percent == 0 {
		releaseID = ""
	}
	if percent > 0 {
		r, err := m.store.GetRelease(ctx, releaseID)
		if err != nil {
			return err
		}
		if r.State != "candidate" && r.State != "approved" && r.State != "active" {
			return fmt.Errorf("release %s is not a candidate", releaseID)
		}
		if err := bcl.VerifySignedReleaseBundle(r.Bundle, m.opts.TrustedKeys); err != nil {
			return err
		}
		if releaseID == channel.ActiveRelease {
			return errors.New("canary release must differ from the active release")
		}
		if _, err := m.compilePrograms(ctx, r); err != nil {
			return fmt.Errorf("canary release compilation failed: %w", err)
		}
	}
	channel.Name = channelName
	channel.CanaryRelease = releaseID
	channel.CanaryPercent = percent
	channel.UpdatedAt = time.Now().UTC()
	return m.store.SetCanary(ctx, channel.ActiveRelease, channel, AuditEvent{CreatedAt: channel.UpdatedAt, Actor: actor, Action: "release.canary", ReleaseID: releaseID, Channel: channelName, Details: map[string]any{"percent": percent}})
}

type ShadowReport struct {
	Channel     string                     `json:"channel"`
	BaseRelease string                     `json:"base_release"`
	Candidate   string                     `json:"candidate_release"`
	Comparison  *bcl.DecisionCompareReport `json:"comparison"`
}

func (m *Manager) ShadowCompare(ctx context.Context, actor, channelName, candidateID, decisionID string, cases []bcl.DecisionBatchCase) (*ShadowReport, error) {
	if actor == "" {
		return nil, errors.New("actor is required")
	}
	if len(cases) == 0 {
		return nil, errors.New("shadow comparison requires at least one case")
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return nil, err
	}
	if channel.ActiveRelease == "" {
		return nil, errors.New("channel has no active release")
	}
	base, err := m.store.GetRelease(ctx, channel.ActiveRelease)
	if err != nil {
		return nil, err
	}
	candidate, err := m.store.GetRelease(ctx, candidateID)
	if err != nil {
		return nil, err
	}
	baseProgram, err := m.compileRelease(ctx, base, decisionID)
	if err != nil {
		return nil, fmt.Errorf("compile active release: %w", err)
	}
	candidateProgram, err := m.compileRelease(ctx, candidate, decisionID)
	if err != nil {
		return nil, fmt.Errorf("compile candidate release: %w", err)
	}
	comparison, err := bcl.CompareDecisionBatch(baseProgram, candidateProgram, decisionID, cases, m.opts.DecisionOptions)
	if err != nil {
		return nil, err
	}
	report := &ShadowReport{Channel: channelName, BaseRelease: base.ID, Candidate: candidate.ID, Comparison: comparison}
	if err := m.store.AppendAudit(ctx, AuditEvent{Actor: actor, Action: "release.shadow_compare", ReleaseID: candidate.ID, Channel: channelName, Details: map[string]any{"decision": decisionID, "case_count": len(cases), "changed_count": len(comparison.ChangedCases)}}); err != nil {
		return nil, err
	}
	return report, nil
}

type ShadowEvaluation struct {
	Channel         string              `json:"channel"`
	BaseRelease     string              `json:"base_release"`
	Candidate       string              `json:"candidate_release"`
	Changed         bool                `json:"changed"`
	Base            *bcl.DecisionResult `json:"base"`
	CandidateResult *bcl.DecisionResult `json:"candidate_result"`
}

// ShadowEvaluate runs the same request against the active and candidate
// release without changing the channel. Only a hash and result metadata enter
// the audit log; the caller's raw decision input is not persisted.
func (m *Manager) ShadowEvaluate(ctx context.Context, actor, channelName, candidateID, decisionID string, input map[string]any) (*ShadowEvaluation, error) {
	if actor == "" {
		return nil, errors.New("actor is required")
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return nil, err
	}
	if channel.ActiveRelease == "" {
		return nil, errors.New("channel has no active release")
	}
	baseRelease, err := m.store.GetRelease(ctx, channel.ActiveRelease)
	if err != nil {
		return nil, err
	}
	candidateRelease, err := m.store.GetRelease(ctx, candidateID)
	if err != nil {
		return nil, err
	}
	baseProgram, err := m.compileRelease(ctx, baseRelease, decisionID)
	if err != nil {
		return nil, fmt.Errorf("compile active release: %w", err)
	}
	candidateProgram, err := m.compileRelease(ctx, candidateRelease, decisionID)
	if err != nil {
		return nil, fmt.Errorf("compile candidate release: %w", err)
	}
	baseResult, err := bcl.EvaluateDecision(baseProgram, decisionID, input, m.opts.DecisionOptions)
	if err != nil {
		return nil, err
	}
	candidateResult, err := bcl.EvaluateDecision(candidateProgram, decisionID, input, m.opts.DecisionOptions)
	if err != nil {
		return nil, err
	}
	changed := !reflect.DeepEqual(baseResult, candidateResult)
	report := &ShadowEvaluation{Channel: channelName, BaseRelease: baseRelease.ID, Candidate: candidateRelease.ID, Changed: changed, Base: baseResult, CandidateResult: candidateResult}
	inputHash := bcl.DecisionResultObservation(baseResult, input, m.opts.DecisionOptions).InputHash
	if err := m.store.AppendAudit(ctx, AuditEvent{Actor: actor, Action: "release.shadow_evaluate", ReleaseID: candidateRelease.ID, Channel: channelName, Details: map[string]any{"decision": decisionID, "input_hash": inputHash, "changed": changed}}); err != nil {
		return nil, err
	}
	return report, nil
}

type CanaryResult struct {
	ReleaseID string              `json:"release_id"`
	Canary    bool                `json:"canary"`
	Decision  *bcl.DecisionResult `json:"decision"`
}

// EvaluateCanary assigns by stable routing key. The key is hashed in memory
// and never persisted or emitted to telemetry.
func (m *Manager) EvaluateCanary(ctx context.Context, channelName, decisionID, routingKey string, input map[string]any) (*CanaryResult, error) {
	if routingKey == "" {
		return nil, errors.New("stable routing key is required for canary assignment")
	}
	channel, err := m.store.GetChannel(ctx, channelName)
	if err != nil {
		return nil, err
	}
	releaseID := channel.ActiveRelease
	canary := false
	if channel.CanaryRelease != "" && channel.CanaryPercent > 0 {
		bucket := routingBucket(routingKey)
		if bucket < channel.CanaryPercent {
			releaseID = channel.CanaryRelease
			canary = true
		}
	}
	if releaseID == "" {
		return nil, errors.New("channel has no active release")
	}
	r, err := m.store.GetRelease(ctx, releaseID)
	if err != nil {
		return nil, err
	}
	program, err := m.compileRelease(ctx, r, decisionID)
	if err != nil {
		return nil, err
	}
	result, err := bcl.EvaluateDecision(program, decisionID, input, m.opts.DecisionOptions)
	if err != nil {
		return nil, err
	}
	if m.opts.Telemetry != nil {
		_ = m.opts.Telemetry.RecordDecision(ctx, bcl.DecisionResultObservation(result, input, m.opts.DecisionOptions))
	}
	return &CanaryResult{ReleaseID: releaseID, Canary: canary, Decision: result}, nil
}

func (m *Manager) compileRelease(ctx context.Context, release Release, decisionID string) (*bcl.DecisionProgram, error) {
	programs, err := m.compilePrograms(ctx, release)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(programs))
	for path := range programs {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if programs[path].Decisions[decisionID] != nil {
			return programs[path], nil
		}
	}
	return nil, fmt.Errorf("decision %q was not found in release %s", decisionID, release.ID)
}

func (m *Manager) compilePrograms(ctx context.Context, release Release) (map[string]*bcl.DecisionProgram, error) {
	cacheKey := release.ID
	m.cacheMu.RLock()
	programs := m.programs[cacheKey]
	m.cacheMu.RUnlock()
	if programs != nil {
		return programs, nil
	}
	if err := bcl.VerifySignedReleaseBundle(release.Bundle, m.opts.TrustedKeys); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "bcl-controlplane-release-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "project")
	if err := bcl.ExtractSignedReleaseBundle(release.Bundle, m.opts.TrustedKeys, dir); err != nil {
		return nil, err
	}
	project, err := bcl.LoadProject(dir)
	if err != nil {
		return nil, err
	}
	if m.opts.ModuleFetch != nil {
		entry, err := project.DefaultEntryFile()
		if err != nil {
			return nil, err
		}
		lock := filepath.Join(project.Root, filepath.FromSlash(project.Lockfile))
		if err := bcl.FetchModules(entry, lock, m.opts.ModuleFetch); err != nil {
			return nil, err
		}
	}
	programs, err = project.Compile(m.opts.DecisionOptions)
	if err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	if existing := m.programs[cacheKey]; existing != nil {
		programs = existing
	} else {
		m.programs[cacheKey] = programs
	}
	m.cacheMu.Unlock()
	return programs, nil
}

func (m *Manager) DispatchActions(ctx context.Context, handler ActionHandler, result *bcl.DecisionResult) error {
	if handler == nil {
		return errors.New("action handler is required")
	}
	if result == nil {
		return errors.New("decision result is required")
	}
	for _, action := range result.Actions {
		if err := handler.HandleAction(ctx, action, result); err != nil {
			return err
		}
	}
	for _, action := range result.Obligations {
		if err := handler.HandleAction(ctx, action, result); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) Release(ctx context.Context, id string) (Release, error) {
	return m.store.GetRelease(ctx, id)
}
func (m *Manager) Approvals(ctx context.Context, id string) ([]Approval, error) {
	return m.store.ListApprovals(ctx, id)
}
func (m *Manager) Releases(ctx context.Context) ([]Release, error) {
	items, err := m.store.ListReleases(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].SubmittedAt.Equal(items[j].SubmittedAt) {
			return items[i].ID < items[j].ID
		}
		return items[i].SubmittedAt.After(items[j].SubmittedAt)
	})
	return items, nil
}
func (m *Manager) Channel(ctx context.Context, name string) (Channel, error) {
	return m.store.GetChannel(ctx, name)
}
func (m *Manager) Audit(ctx context.Context, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return m.store.ListAudit(ctx, limit)
}

func validName(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r)) {
			return false
		}
	}
	return true
}

func routingBucket(key string) int {
	sum := sha256.Sum256([]byte(key))
	return int(binary.BigEndian.Uint64(sum[:8]) % 100)
}
