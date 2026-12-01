ALTER TABLE issue_sync_bindings DROP CONSTRAINT issue_sync_bindings_project_id_key;

-- Do not record a successful upgrade if a differently named unique index still
-- enforces the old project-only identity.
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM pg_index i
    JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attname = 'project_id'
    WHERE i.indrelid = 'issue_sync_bindings'::regclass
      AND i.indisunique AND i.indnkeyatts = 1 AND i.indkey[0] = a.attnum
  ) THEN
    RAISE EXCEPTION 'project-only unique index remains on issue_sync_bindings';
  END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_sync_bindings_identity ON issue_sync_bindings(project_id, provider, source_key);
