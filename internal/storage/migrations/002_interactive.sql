ALTER TABLE rules ADD COLUMN revision INTEGER NOT NULL DEFAULT 1;
ALTER TABLE rules ADD COLUMN removed INTEGER NOT NULL DEFAULT 0 CHECK (removed IN (0,1));
CREATE INDEX rules_active ON rules(removed,active);

CREATE TABLE catalog_items (
    slug TEXT PRIMARY KEY,
    item TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE bot_offsets (
    bot TEXT PRIMARY KEY,
    next_id INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE bot_sessions (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    body TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY(bot,user_id,chat_id)
) WITHOUT ROWID;
CREATE INDEX bot_sessions_expiry ON bot_sessions(expires_at);

CREATE TABLE bot_preferences (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    body TEXT NOT NULL,
    PRIMARY KEY(bot,user_id)
) WITHOUT ROWID;

CREATE TABLE bot_replies (
    bot TEXT NOT NULL,
    update_id INTEGER NOT NULL,
    body TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY(bot,update_id)
) WITHOUT ROWID;
CREATE INDEX bot_replies_expiry ON bot_replies(expires_at);

CREATE TABLE bot_callbacks (
    token TEXT PRIMARY KEY,
    bot TEXT NOT NULL,
    chat_id INTEGER NOT NULL,
    rule_id TEXT NOT NULL REFERENCES rules(id),
    revision INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX bot_callbacks_expiry ON bot_callbacks(expires_at);

ALTER TABLE notifications ADD COLUMN rule_revision INTEGER NOT NULL DEFAULT 1;
