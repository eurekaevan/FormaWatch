ALTER TABLE notifications ADD COLUMN price INTEGER;
ALTER TABLE notifications ADD COLUMN suppress_retry INTEGER NOT NULL DEFAULT 0 CHECK(suppress_retry IN (0,1));
ALTER TABLE notifications ADD COLUMN item_slug TEXT;
ALTER TABLE rules ADD COLUMN completed_at INTEGER;
ALTER TABLE rules ADD COLUMN trade_price INTEGER CHECK(trade_price BETWEEN 1 AND 900000);
ALTER TABLE rules ADD COLUMN created_at INTEGER;
CREATE INDEX rules_slug ON rules(json_extract(config,'$.Slug')) WHERE removed=0;
CREATE INDEX notifications_rule_recent ON notifications(rule_id,created_at DESC,id DESC);
CREATE INDEX notifications_recent ON notifications(created_at DESC,id DESC) WHERE rule_id IS NOT NULL;
CREATE INDEX low_price_events_recent ON low_price_events(collected_at DESC,id DESC);
CREATE INDEX listing_snapshots_latest ON listing_snapshots(rule_id,collected_at DESC,id DESC);

CREATE TABLE bot_navigation (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL DEFAULT 0,
    generation TEXT NOT NULL,
    PRIMARY KEY(bot,user_id,chat_id)
) WITHOUT ROWID;

CREATE TABLE bot_collections (
    bot TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('favorite','search','visit')),
    entry TEXT NOT NULL,
    body TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(bot,user_id,kind,entry)
) WITHOUT ROWID;
CREATE INDEX bot_collections_recent ON bot_collections(bot,user_id,kind,updated_at DESC,entry);
