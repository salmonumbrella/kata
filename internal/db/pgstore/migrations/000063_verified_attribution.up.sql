ALTER TABLE events ADD COLUMN model_lookup TEXT;
ALTER TABLE events ADD COLUMN model_lookup_due TEXT;
ALTER TABLE events ADD COLUMN model TEXT;
ALTER TABLE events ADD COLUMN harness TEXT;
ALTER TABLE events ADD COLUMN matched_by TEXT;
CREATE INDEX idx_events_model_lookup_due ON events(model_lookup_due) WHERE model_lookup_due IS NOT NULL;
