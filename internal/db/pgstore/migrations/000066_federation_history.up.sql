CREATE TABLE federation_history_events (
  id                  BIGINT NOT NULL,
  uid                 TEXT NOT NULL PRIMARY KEY,
  origin_instance_uid TEXT NOT NULL,
  project_id          BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  envelope_project_uid TEXT,
  project_name        TEXT NOT NULL,
  issue_uid           TEXT,
  related_issue_uid   TEXT,
  type                TEXT NOT NULL,
  actor               TEXT NOT NULL,
  payload             TEXT NOT NULL DEFAULT '{}',
  hlc_physical_ms     BIGINT NOT NULL,
  hlc_counter         BIGINT NOT NULL,
  content_hash        TEXT NOT NULL,
  created_at          TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
);
CREATE INDEX idx_events_federation_enabled ON events(project_id, id) WHERE type = 'project.federation_enabled';
CREATE INDEX idx_history_project ON federation_history_events(project_id, created_at);
CREATE INDEX idx_history_created ON federation_history_events(created_at);
CREATE INDEX idx_history_issue ON federation_history_events(issue_uid, id);
CREATE INDEX idx_history_related ON federation_history_events(related_issue_uid, id);

CREATE TABLE federation_history_backfills (
  project_id BIGINT PRIMARY KEY REFERENCES federation_bindings(project_id) ON DELETE CASCADE,
  after_id BIGINT NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT ''
);
