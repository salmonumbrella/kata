CREATE TABLE cron_reservations (
  run_uid TEXT PRIMARY KEY NOT NULL,
  project_id BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  job_uid TEXT NOT NULL,
  occurrence_key TEXT NOT NULL,
  definition_event_uid TEXT NOT NULL,
  actor TEXT NOT NULL,
  executor_label TEXT NOT NULL,
  authority_instance_uid TEXT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE (project_id, job_uid, occurrence_key)
);
