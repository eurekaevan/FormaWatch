ALTER TABLE rules ADD COLUMN low_since INTEGER NOT NULL DEFAULT 0;

CREATE TABLE low_watch_state (
    rule_id TEXT PRIMARY KEY REFERENCES rules(id),
    initial_price INTEGER NOT NULL CHECK(initial_price > 0),
    current_price INTEGER NOT NULL CHECK(current_price > 0),
    lowest_price INTEGER NOT NULL CHECK(lowest_price > 0),
    previous_low INTEGER,
    initialized_at INTEGER NOT NULL,
    broken_at INTEGER,
    break_count INTEGER NOT NULL DEFAULT 0,
    checked_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE low_price_events (
    id INTEGER PRIMARY KEY,
    rule_id TEXT NOT NULL REFERENCES rules(id),
    rule_revision INTEGER NOT NULL,
    slug TEXT NOT NULL,
    order_id TEXT NOT NULL,
    initial_price INTEGER NOT NULL,
    previous_low INTEGER NOT NULL,
    new_low INTEGER NOT NULL CHECK(new_low > 0 AND new_low < previous_low),
    collected_at INTEGER NOT NULL
);
CREATE INDEX low_price_events_rule ON low_price_events(rule_id, id);

ALTER TABLE notifications ADD COLUMN low_event_id INTEGER REFERENCES low_price_events(id);
CREATE UNIQUE INDEX notifications_low_event ON notifications(low_event_id) WHERE low_event_id IS NOT NULL;

