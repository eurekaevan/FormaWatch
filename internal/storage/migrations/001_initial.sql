CREATE TABLE items (
    slug TEXT NOT NULL,
    language TEXT NOT NULL,
    item_id TEXT NOT NULL,
    name TEXT NOT NULL,
    max_rank INTEGER,
    fetched_at INTEGER NOT NULL,
    PRIMARY KEY (slug, language)
) WITHOUT ROWID;

CREATE TABLE rules (
    id TEXT PRIMARY KEY,
    config TEXT NOT NULL,
    policy TEXT NOT NULL,
    active INTEGER NOT NULL CHECK (active IN (0, 1))
);

CREATE TABLE listing_snapshots (
    id INTEGER PRIMARY KEY,
    rule_id TEXT NOT NULL REFERENCES rules(id),
    collected_at INTEGER NOT NULL,
    market_source TEXT NOT NULL,
    rule_config TEXT NOT NULL,
    api_version TEXT NOT NULL,
    quote_json TEXT NOT NULL,
    new_orders INTEGER NOT NULL,
    price_changes INTEGER NOT NULL,
    threshold_entries INTEGER NOT NULL
);
CREATE INDEX listing_snapshots_time ON listing_snapshots(collected_at);
CREATE INDEX listing_snapshots_rule ON listing_snapshots(rule_id, collected_at);

CREATE TABLE order_state (
    rule_id TEXT NOT NULL REFERENCES rules(id),
    order_id TEXT NOT NULL,
    price INTEGER NOT NULL,
    qualifying INTEGER NOT NULL CHECK (qualifying IN (0, 1)),
    handled INTEGER NOT NULL CHECK (handled IN (0, 1)),
    last_seen INTEGER NOT NULL,
    present INTEGER NOT NULL DEFAULT 1 CHECK (present IN (0, 1)),
    last_attempt INTEGER NOT NULL DEFAULT 0,
    payload TEXT NOT NULL,
    PRIMARY KEY (rule_id, order_id)
) WITHOUT ROWID;
CREATE INDEX order_state_time ON order_state(last_seen);

CREATE TABLE task_state (
    rule_id TEXT PRIMARY KEY REFERENCES rules(id),
    started_at INTEGER NOT NULL,
    finished_at INTEGER,
    outcome TEXT NOT NULL,
    detail TEXT NOT NULL
);

CREATE TABLE notifications (
    id INTEGER PRIMARY KEY,
    rule_id TEXT REFERENCES rules(id),
    order_id TEXT,
    text TEXT NOT NULL,
    destination TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('queued','sending','sent','failed','cancelled','uncertain')),
    attempts INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    next_attempt INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    message_id INTEGER,
    error TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX notifications_one_order
    ON notifications(rule_id, order_id) WHERE state IN ('queued','sending') AND rule_id IS NOT NULL;
CREATE INDEX notifications_ready ON notifications(state, next_attempt, id);
CREATE INDEX notifications_history ON notifications(updated_at);

CREATE TABLE service_state (
    key TEXT PRIMARY KEY,
    value INTEGER NOT NULL
) WITHOUT ROWID;
