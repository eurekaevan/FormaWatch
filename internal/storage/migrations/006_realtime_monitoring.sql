ALTER TABLE price_samples ADD COLUMN observation_source TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE low_price_events ADD COLUMN observation_source TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE price_events ADD COLUMN observation_source TEXT NOT NULL DEFAULT 'legacy';
ALTER TABLE notifications ADD COLUMN observation_source TEXT NOT NULL DEFAULT 'legacy';

CREATE TABLE rule_observations (
    rule_id TEXT PRIMARY KEY REFERENCES rules(id),
    scheduled_at INTEGER,
    event_at INTEGER,
    event_source TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
