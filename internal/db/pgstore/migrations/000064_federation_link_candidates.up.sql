
CREATE TABLE federation_link_candidates (
  event_uid TEXT NOT NULL REFERENCES events(uid) ON DELETE CASCADE,
  from_uid TEXT NOT NULL,
  type TEXT NOT NULL,
  to_uid TEXT NOT NULL,
  PRIMARY KEY(event_uid,from_uid,type,to_uid)
);
CREATE INDEX idx_link_pending_from ON federation_link_state(scope,from_uid) WHERE pending_from;
CREATE INDEX idx_link_pending_to ON federation_link_state(scope,to_uid) WHERE pending_to;
CREATE INDEX idx_link_candidate_source ON federation_link_candidates(from_uid,type,to_uid,event_uid);
CREATE INDEX idx_link_candidate_peer ON federation_link_candidates(to_uid);
CREATE TABLE federation_link_gaps (
  event_uid TEXT PRIMARY KEY NOT NULL REFERENCES events(uid) ON DELETE CASCADE,
  project_id BIGINT NOT NULL
);
CREATE INDEX idx_link_gap_project ON federation_link_gaps(project_id);
CREATE TABLE federation_link_coverage (
  project_id BIGINT PRIMARY KEY NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  scope TEXT NOT NULL,
  has_moves BOOLEAN NOT NULL
);
CREATE TABLE federation_link_arrivals (
  project_id BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  issue_uid TEXT NOT NULL,
  PRIMARY KEY(project_id,issue_uid)
);
CREATE INDEX idx_link_relocations ON events(issue_uid) WHERE type IN ('issue.moved','sync.reset_required');
CREATE INDEX idx_events_project_author_rewrite ON events(project_id) WHERE type='project.author_rewritten';

CREATE FUNCTION track_link_source() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'INSERT' THEN
    DELETE FROM federation_link_coverage WHERE project_id=OLD.project_id;
  END IF;
  IF TG_OP <> 'DELETE' AND NEW.issue_uid IS NOT NULL AND EXISTS (
    SELECT 1 FROM events WHERE issue_uid=NEW.issue_uid AND type IN ('issue.moved','sync.reset_required')
  ) THEN
    DELETE FROM federation_link_coverage WHERE project_id IN (
      SELECT project_id FROM issues WHERE uid=NEW.issue_uid
      UNION ALL SELECT project_id FROM events WHERE issue_uid=NEW.issue_uid
    );
  END IF;
  IF TG_OP <> 'DELETE' AND NEW.type IN ('issue.created','issue.snapshot','issue.moved','issue.linked','issue.unlinked','issue.links_changed') THEN
    INSERT INTO federation_link_gaps(event_uid,project_id) VALUES(NEW.uid,NEW.project_id)
      ON CONFLICT(event_uid) DO UPDATE SET project_id=excluded.project_id;
  END IF;
  RETURN NULL;
END;
$$;
CREATE TRIGGER trg_link_source AFTER INSERT OR DELETE OR UPDATE OF
  uid,project_id,issue_uid,related_issue_uid,type,payload,origin_instance_uid,actor,hlc_physical_ms,hlc_counter
  ON events FOR EACH ROW EXECUTE FUNCTION track_link_source();

CREATE FUNCTION invalidate_link_coverage() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME IN ('federation_link_candidates','federation_link_operations') THEN
    INSERT INTO federation_link_gaps(event_uid,project_id)
      SELECT uid,project_id FROM events WHERE uid=OLD.event_uid ON CONFLICT DO NOTHING;
  ELSIF TG_TABLE_NAME='issues' AND TG_OP='UPDATE' THEN
    IF OLD.project_id IS DISTINCT FROM NEW.project_id OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at THEN
      DELETE FROM federation_link_coverage WHERE project_id IN (OLD.project_id,NEW.project_id);
    END IF;
  ELSIF TG_TABLE_NAME='issues' AND TG_OP='INSERT' THEN
    IF EXISTS(SELECT 1 FROM events WHERE issue_uid=NEW.uid AND type IN ('issue.moved','sync.reset_required')) THEN
      DELETE FROM federation_link_coverage WHERE project_id=NEW.project_id;
    ELSIF EXISTS(SELECT 1 FROM federation_link_candidates WHERE from_uid=NEW.uid)
       OR EXISTS(SELECT 1 FROM federation_link_candidates WHERE to_uid=NEW.uid) THEN
      INSERT INTO federation_link_arrivals(project_id,issue_uid) VALUES(NEW.project_id,NEW.uid)
        ON CONFLICT DO NOTHING;
    END IF;
  ELSE
    DELETE FROM federation_link_coverage;
  END IF;
  RETURN NULL;
END;
$$;
CREATE TRIGGER trg_link_operation_loss AFTER DELETE OR UPDATE ON federation_link_operations
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_candidate_loss AFTER DELETE OR UPDATE ON federation_link_candidates
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_endpoint AFTER INSERT OR DELETE OR UPDATE OF project_id,deleted_at ON issues
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_binding AFTER INSERT OR DELETE OR UPDATE OF role,hub_url,hub_project_uid,enabled,relay_config ON federation_bindings
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_archive AFTER UPDATE OF deleted_at ON projects
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_root_removed AFTER DELETE ON federation_root_keys
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
CREATE TRIGGER trg_link_receipt_removed AFTER DELETE ON federation_event_provenance
  FOR EACH ROW EXECUTE FUNCTION invalidate_link_coverage();
