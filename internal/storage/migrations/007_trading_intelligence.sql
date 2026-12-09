CREATE TABLE trades (
    seq INTEGER PRIMARY KEY,
    id TEXT NOT NULL,
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    position_key TEXT NOT NULL,
    item TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('buy','sell','opening','remove')),
    quantity INTEGER NOT NULL CHECK(quantity BETWEEN 1 AND 1000000000),
    platinum INTEGER CHECK(platinum BETWEEN 0 AND 1000000000),
    traded_at INTEGER NOT NULL,
    recorded_at INTEGER NOT NULL,
    rule_id TEXT NOT NULL DEFAULT '',
    event_id INTEGER,
    event_kind TEXT NOT NULL DEFAULT '',
    notes TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 1,
    voided INTEGER NOT NULL DEFAULT 0 CHECK(voided IN (0,1)),
    UNIQUE(bot,user_id,id),
    CHECK((kind='opening') OR (kind IN ('buy','sell') AND platinum IS NOT NULL) OR (kind='remove' AND platinum IS NULL))
);
CREATE INDEX trades_position ON trades(bot,user_id,position_key,traded_at,seq) WHERE voided=0;
CREATE INDEX trades_history ON trades(bot,user_id,traded_at,seq);

CREATE TABLE trade_corrections (
    trade_seq INTEGER NOT NULL REFERENCES trades(seq),
    revision INTEGER NOT NULL,
    corrected_at INTEGER NOT NULL,
    previous TEXT NOT NULL,
    PRIMARY KEY(trade_seq,revision)
) WITHOUT ROWID;

CREATE TABLE digest_preferences (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    cadence TEXT NOT NULL CHECK(cadence IN ('daily','weekly')),
    zone TEXT NOT NULL,
    minute INTEGER NOT NULL CHECK(minute BETWEEN 0 AND 1439),
    pool TEXT NOT NULL,
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    revision INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY(bot,user_id)
) WITHOUT ROWID;

CREATE TABLE digest_deliveries (
    id INTEGER PRIMARY KEY,
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    period TEXT NOT NULL,
    preference_revision INTEGER NOT NULL DEFAULT 1,
    text TEXT NOT NULL,
    generated_at INTEGER NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('queued','sending','sent','failed','uncertain','cancelled')),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    message_id INTEGER,
    error TEXT NOT NULL DEFAULT '',
    UNIQUE(bot,user_id,period)
);
CREATE INDEX digest_pending ON digest_deliveries(bot,next_attempt,id) WHERE state='queued';

ALTER TABLE bot_callbacks ADD COLUMN event_id INTEGER;
ALTER TABLE bot_callbacks ADD COLUMN event_kind TEXT NOT NULL DEFAULT '';

CREATE TABLE bot_collections_v7 (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('favorite','search','visit','pools') OR kind GLOB 'custom/?*'),
    entry TEXT NOT NULL,
    body TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(bot,user_id,kind,entry)
) WITHOUT ROWID;
INSERT INTO bot_collections_v7 SELECT bot,user_id,kind,entry,body,updated_at FROM bot_collections;
DROP TABLE bot_collections;
ALTER TABLE bot_collections_v7 RENAME TO bot_collections;
CREATE INDEX bot_collections_recent ON bot_collections(bot,user_id,kind,updated_at DESC,entry);
