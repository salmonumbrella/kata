CREATE INDEX idx_events_project_level ON events(project_id, id) WHERE type LIKE 'project.%';

CREATE TABLE event_link_peers (
  issue_uid TEXT NOT NULL,
  event_id  BIGINT NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  PRIMARY KEY (issue_uid, event_id)
);
CREATE INDEX idx_event_link_peers_event ON event_link_peers(event_id);

CREATE OR REPLACE FUNCTION event_link_peer_refs(p_related TEXT, p_payload TEXT) RETURNS SETOF TEXT LANGUAGE sql IMMUTABLE AS $$
  WITH doc AS (SELECT p_payload::jsonb AS j)
  SELECT p_related
  UNION ALL
  SELECT doc.j->>k FROM doc, unnest(ARRAY['from_uid','to_uid','link_from_uid','link_to_uid','from_issue_uid','to_issue_uid','parent_set_uid','parent_removed_uid']) k
   WHERE jsonb_typeof(doc.j->k) = 'string'
  UNION ALL
  SELECT v #>> '{}' FROM doc, unnest(ARRAY['blocks_added_uids','blocks_removed_uids','blocked_by_added_uids','blocked_by_removed_uids','related_added_uids','related_removed_uids']) k,
         jsonb_array_elements(CASE WHEN jsonb_typeof(doc.j->k) = 'array' THEN doc.j->k ELSE '[]'::jsonb END) v
   WHERE jsonb_typeof(v) = 'string'
  UNION ALL
  SELECT l->>'to_issue_uid' FROM doc, unnest(ARRAY[doc.j->'links', doc.j->'snapshot'->'links']) links,
         jsonb_array_elements(CASE WHEN jsonb_typeof(links) = 'array' THEN links ELSE '[]'::jsonb END) l
   WHERE jsonb_typeof(l->'to_issue_uid') = 'string'
$$;

CREATE OR REPLACE FUNCTION index_event_link_peers() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'UPDATE' THEN
    DELETE FROM event_link_peers WHERE event_id = OLD.id;
  END IF;
  IF NEW.type IN ('issue.created','issue.snapshot','issue.moved','issue.linked','issue.unlinked','issue.links_changed') THEN
    INSERT INTO event_link_peers(issue_uid, event_id)
    SELECT DISTINCT ref, NEW.id FROM event_link_peer_refs(NEW.related_issue_uid, NEW.payload) ref
     WHERE ref IS NOT NULL AND ref <> ''
    ON CONFLICT DO NOTHING;
  END IF;
  RETURN NULL;
END $$;

CREATE TRIGGER trg_event_link_peers_insert
  AFTER INSERT ON events
  FOR EACH ROW EXECUTE FUNCTION index_event_link_peers();
CREATE TRIGGER trg_event_link_peers_update
  AFTER UPDATE OF type, related_issue_uid, payload ON events
  FOR EACH ROW EXECUTE FUNCTION index_event_link_peers();

INSERT INTO event_link_peers(issue_uid, event_id)
SELECT DISTINCT ref, e.id
  FROM events e, event_link_peer_refs(e.related_issue_uid, e.payload) ref
 WHERE e.type IN ('issue.created','issue.snapshot','issue.moved','issue.linked','issue.unlinked','issue.links_changed')
   AND ref IS NOT NULL AND ref <> ''
ON CONFLICT DO NOTHING;
