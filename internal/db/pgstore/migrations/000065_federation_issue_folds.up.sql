CREATE TABLE federation_issue_folds (
  issue_uid TEXT PRIMARY KEY NOT NULL,
  covered_id BIGINT NOT NULL,
  state TEXT NOT NULL
);

CREATE FUNCTION invalidate_federation_issue_fold() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'INSERT' THEN
    DELETE FROM federation_issue_folds WHERE issue_uid=OLD.issue_uid;
  END IF;
  IF TG_OP <> 'DELETE' THEN
    DELETE FROM federation_issue_folds WHERE issue_uid=NEW.issue_uid AND covered_id>=NEW.id;
  END IF;
  RETURN NULL;
END;
$$;
CREATE TRIGGER trg_events_invalidate_fold AFTER INSERT OR DELETE OR UPDATE OF
 id,uid,origin_instance_uid,project_id,issue_uid,related_issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at
 ON events FOR EACH ROW EXECUTE FUNCTION invalidate_federation_issue_fold();
