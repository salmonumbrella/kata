CREATE TABLE federation_history_transfers (
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 issue_uid TEXT NOT NULL,
 horizon_event_id BIGINT NOT NULL,
 acknowledged_through_event_id BIGINT NOT NULL DEFAULT 0,
 hub_reset_after_event_id BIGINT NOT NULL DEFAULT 0,
 complete INTEGER NOT NULL DEFAULT 0,
 started_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(project_uid,issue_uid)
);
CREATE TABLE federation_history_events (
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 issue_uid TEXT NOT NULL,
 event_uid TEXT NOT NULL,
 hub_event_id BIGINT NOT NULL,
 content_hash TEXT NOT NULL,
 envelope TEXT NOT NULL,
 PRIMARY KEY(project_uid,event_uid),
 UNIQUE(project_uid,issue_uid,hub_event_id)
);
CREATE INDEX idx_federation_history_events_issue ON federation_history_events(project_uid,issue_uid,hub_event_id);
