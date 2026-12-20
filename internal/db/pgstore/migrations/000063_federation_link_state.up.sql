
CREATE TABLE federation_link_operations (
  event_uid TEXT PRIMARY KEY NOT NULL REFERENCES events(uid) ON DELETE CASCADE,
  operations TEXT NOT NULL
);

CREATE TABLE federation_link_state (
  scope TEXT NOT NULL,
  from_uid TEXT NOT NULL,
  to_uid TEXT NOT NULL,
  type TEXT NOT NULL,
  event_uid TEXT NOT NULL REFERENCES events(uid) ON DELETE CASCADE,
  state TEXT NOT NULL,
  pending_from BOOLEAN NOT NULL,
  pending_to BOOLEAN NOT NULL,
  PRIMARY KEY(scope,from_uid,to_uid,type)
);
CREATE INDEX idx_federation_link_state_event ON federation_link_state(event_uid);
