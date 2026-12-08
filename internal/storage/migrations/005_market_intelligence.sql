CREATE TABLE price_samples (
    series TEXT NOT NULL,
    collected_at INTEGER NOT NULL,
    price INTEGER CHECK(price > 0),
    listings INTEGER NOT NULL CHECK(listings >= 0),
    api_version TEXT NOT NULL,
    PRIMARY KEY(series,collected_at)
) WITHOUT ROWID;
CREATE INDEX price_samples_retention ON price_samples(collected_at);

CREATE TABLE strategy_state (
    rule_id TEXT PRIMARY KEY REFERENCES rules(id),
    collected_at INTEGER NOT NULL,
    valid_at INTEGER NOT NULL,
    current_price INTEGER,
    baseline REAL NOT NULL,
    anomaly_price INTEGER NOT NULL,
    sample_count INTEGER NOT NULL,
    covered_ms INTEGER NOT NULL,
    sufficient INTEGER NOT NULL
) WITHOUT ROWID;
ALTER TABLE rules ADD COLUMN strategy_since INTEGER NOT NULL DEFAULT 0;

CREATE TABLE price_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id TEXT NOT NULL REFERENCES rules(id),
    rule_revision INTEGER NOT NULL,
    strategy TEXT NOT NULL,
    slug TEXT NOT NULL,
    series TEXT NOT NULL,
    collected_at INTEGER NOT NULL,
    price INTEGER NOT NULL,
    baseline REAL NOT NULL,
    statistics TEXT NOT NULL,
    sample_count INTEGER NOT NULL,
    covered_ms INTEGER NOT NULL,
    reason TEXT NOT NULL,
    summary TEXT NOT NULL,
    delivery_status TEXT NOT NULL,
    UNIQUE(rule_id,series,collected_at)
);
CREATE INDEX price_events_series ON price_events(series,collected_at);
CREATE INDEX price_events_rule_recent ON price_events(rule_id,collected_at DESC);
CREATE INDEX price_events_retention ON price_events(collected_at);
ALTER TABLE notifications ADD COLUMN price_event_id INTEGER REFERENCES price_events(id);
CREATE UNIQUE INDEX notification_price_event ON notifications(price_event_id) WHERE price_event_id IS NOT NULL;
CREATE TRIGGER price_event_delivery AFTER UPDATE OF state ON notifications WHEN NEW.price_event_id IS NOT NULL
BEGIN
    UPDATE price_events SET delivery_status=NEW.state WHERE id=NEW.price_event_id;
END;
