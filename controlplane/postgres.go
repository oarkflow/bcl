package controlplane

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oarkflow/bcl"
)

// PostgresStore uses database/sql and a caller-provided PostgreSQL driver, so
// the optional control plane does not force a driver dependency on BCL users.
type PostgresStore struct{ DB *sql.DB }

var _ Store = (*PostgresStore)(nil)

func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	if db == nil {
		return nil, errors.New("postgres database handle is required")
	}
	return &PostgresStore{DB: db}, nil
}

// Migrate creates the reference PostgreSQL schema. Run it during deployment,
// not during request handling.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("postgres database handle is required")
	}
	_, err := s.DB.ExecContext(ctx, postgresSchema)
	return err
}

//go:embed postgres/schema.sql
var postgresSchema string

func (s *PostgresStore) CreateRelease(ctx context.Context, r Release, event AuditEvent) error {
	bundle, err := json.Marshal(r.Bundle)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO bcl_releases(id,project,digest,state,bundle,submitted_by,submitted_at,previous_release_id) VALUES($1,$2,$3,$4,$5::jsonb,$6,$7,NULLIF($8,''))`, r.ID, r.Project, r.Digest, r.State, bundle, r.SubmittedBy, r.SubmittedAt, r.PreviousReleaseID); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) GetRelease(ctx context.Context, id string) (Release, error) {
	return scanRelease(s.DB.QueryRowContext(ctx, `SELECT id,project,digest,state,bundle,submitted_by,submitted_at,COALESCE(previous_release_id,'') FROM bcl_releases WHERE id=$1`, id))
}

func (s *PostgresStore) ListReleases(ctx context.Context) ([]Release, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,project,digest,state,submitted_by,submitted_at,COALESCE(previous_release_id,'') FROM bcl_releases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		var r Release
		if err := rows.Scan(&r.ID, &r.Project, &r.Digest, &r.State, &r.SubmittedBy, &r.SubmittedAt, &r.PreviousReleaseID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(...any) error }

func scanRelease(row rowScanner) (Release, error) {
	var r Release
	var raw []byte
	err := row.Scan(&r.ID, &r.Project, &r.Digest, &r.State, &raw, &r.SubmittedBy, &r.SubmittedAt, &r.PreviousReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return Release{}, ErrNotFound
	}
	if err != nil {
		return Release{}, err
	}
	var bundle bcl.SignedReleaseBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return Release{}, fmt.Errorf("decode stored signed bundle: %w", err)
	}
	r.Bundle = &bundle
	return r, nil
}

func (s *PostgresStore) AddApproval(ctx context.Context, a Approval, event AuditEvent) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM bcl_releases WHERE id=$1 FOR UPDATE`, a.ReleaseID).Scan(&state); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if state != "candidate" && state != "approved" {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO bcl_approvals(release_id,actor,comment,created_at) VALUES($1,$2,$3,$4)`, a.ReleaseID, a.Actor, a.Comment, a.CreatedAt); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *PostgresStore) ListApprovals(ctx context.Context, id string) ([]Approval, error) {
	if _, err := s.GetRelease(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT release_id,actor,comment,created_at FROM bcl_approvals WHERE release_id=$1 ORDER BY created_at,actor`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		var a Approval
		if err := rows.Scan(&a.ReleaseID, &a.Actor, &a.Comment, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *PostgresStore) GetChannel(ctx context.Context, name string) (Channel, error) {
	var c Channel
	err := s.DB.QueryRowContext(ctx, `SELECT name,COALESCE(active_release,''),COALESCE(previous_release_id,''),COALESCE(canary_release,''),canary_percent,updated_at FROM bcl_channels WHERE name=$1`, name).Scan(&c.Name, &c.ActiveRelease, &c.PreviousReleaseID, &c.CanaryRelease, &c.CanaryPercent, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{Name: name}, nil
	}
	return c, err
}
func (s *PostgresStore) SetCanary(ctx context.Context, expectedActive string, c Channel, event AuditEvent) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkChannelActive(ctx, tx, c.Name, expectedActive); err != nil {
		return err
	}
	if c.CanaryRelease != "" {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM bcl_releases WHERE id=$1 FOR UPDATE`, c.CanaryRelease).Scan(&state); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if state != "candidate" && state != "approved" && state != "active" {
			return ErrConflict
		}
	}
	if err := upsertChannel(ctx, tx, c); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *PostgresStore) CommitTransition(ctx context.Context, expectedActive string, c Channel, updates map[string]ReleaseUpdate, event AuditEvent) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkChannelActive(ctx, tx, c.Name, expectedActive); err != nil {
		return err
	}
	for id, update := range updates {
		result, err := tx.ExecContext(ctx, `UPDATE bcl_releases SET state=CASE WHEN $2 IN ('superseded','rolled_back') AND EXISTS(SELECT 1 FROM bcl_channels WHERE active_release=$1 AND name<>$4) THEN 'active' ELSE $2 END, previous_release_id=CASE WHEN $2='active' THEN NULLIF($3,'') ELSE previous_release_id END WHERE id=$1`, id, update.State, update.PreviousReleaseID, c.Name)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrNotFound
		}
	}
	if err := upsertChannel(ctx, tx, c); err != nil {
		return err
	}
	if err := insertAudit(ctx, tx, event); err != nil {
		return err
	}
	return tx.Commit()
}

func checkChannelActive(ctx context.Context, tx *sql.Tx, name, expected string) error {
	// Create a placeholder row within this transaction so concurrent first-time
	// promotions serialize on the channel's primary-key lock.
	if _, err := tx.ExecContext(ctx, `INSERT INTO bcl_channels(name,updated_at) VALUES($1,$2) ON CONFLICT(name) DO NOTHING`, name, time.Now().UTC()); err != nil {
		return err
	}
	var active string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(active_release,'') FROM bcl_channels WHERE name=$1 FOR UPDATE`, name).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		active = ""
	} else if err != nil {
		return err
	}
	if active != expected {
		return ErrConflict
	}
	return nil
}
func upsertChannel(ctx context.Context, tx *sql.Tx, c Channel) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO bcl_channels(name,active_release,previous_release_id,canary_release,canary_percent,updated_at) VALUES($1,NULLIF($2,''),NULLIF($3,''),NULLIF($4,''),$5,$6) ON CONFLICT(name) DO UPDATE SET active_release=EXCLUDED.active_release,previous_release_id=EXCLUDED.previous_release_id,canary_release=EXCLUDED.canary_release,canary_percent=EXCLUDED.canary_percent,updated_at=EXCLUDED.updated_at`, c.Name, c.ActiveRelease, c.PreviousReleaseID, c.CanaryRelease, c.CanaryPercent, c.UpdatedAt)
	return err
}
func (s *PostgresStore) AppendAudit(ctx context.Context, e AuditEvent) error {
	return insertAudit(ctx, s.DB, e)
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertAudit(ctx context.Context, db execer, e AuditEvent) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	details, err := json.Marshal(e.Details)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO bcl_audit(created_at,actor,action,release_id,channel,details) VALUES($1,$2,$3,NULLIF($4,''),NULLIF($5,''),$6::jsonb)`, e.CreatedAt, e.Actor, e.Action, e.ReleaseID, e.Channel, details)
	return err
}
func (s *PostgresStore) ListAudit(ctx context.Context, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id,created_at,actor,action,COALESCE(release_id,''),COALESCE(channel,''),details FROM bcl_audit ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEvent
	for rows.Next() {
		var e AuditEvent
		var raw []byte
		if err := rows.Scan(&e.ID, &e.CreatedAt, &e.Actor, &e.Action, &e.ReleaseID, &e.Channel, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &e.Details); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
