CREATE TABLE IF NOT EXISTS bcl_releases (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  digest TEXT NOT NULL UNIQUE,
  state TEXT NOT NULL,
  bundle JSONB NOT NULL,
  submitted_by TEXT NOT NULL,
  submitted_at TIMESTAMPTZ NOT NULL,
  previous_release_id TEXT NULL REFERENCES bcl_releases(id)
);

CREATE TABLE IF NOT EXISTS bcl_approvals (
  release_id TEXT NOT NULL REFERENCES bcl_releases(id),
  actor TEXT NOT NULL,
  comment TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (release_id, actor)
);

CREATE TABLE IF NOT EXISTS bcl_channels (
  name TEXT PRIMARY KEY,
  active_release TEXT NULL REFERENCES bcl_releases(id),
  previous_release_id TEXT NULL REFERENCES bcl_releases(id),
  canary_release TEXT NULL REFERENCES bcl_releases(id),
  canary_percent INTEGER NOT NULL DEFAULT 0 CHECK (canary_percent BETWEEN 0 AND 99),
  updated_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE bcl_channels ADD COLUMN IF NOT EXISTS previous_release_id TEXT NULL REFERENCES bcl_releases(id);

CREATE TABLE IF NOT EXISTS bcl_audit (
  id BIGSERIAL PRIMARY KEY,
  created_at TIMESTAMPTZ NOT NULL,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  release_id TEXT NULL,
  channel TEXT NULL,
  details JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS bcl_audit_created_at_idx ON bcl_audit(created_at DESC);
