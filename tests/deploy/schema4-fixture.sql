-- Load into a database created and seeded by the released v0.3.0 daemon.
.bail on
.timeout 5000
PRAGMA foreign_keys=ON;
BEGIN IMMEDIATE;
UPDATE rules SET revision=3 WHERE id='threshold';
UPDATE rules SET revision=4, active=0 WHERE id='paused';
UPDATE rules SET revision=5, active=0, completed_at=unixepoch()*1000, trade_price=31 WHERE id='completed';
UPDATE rules SET revision=6, active=0, removed=1 WHERE id='deleted';
INSERT INTO listing_snapshots(rule_id,collected_at,market_source,rule_config,api_version,quote_json,new_orders,price_changes,threshold_entries)
SELECT id,unixepoch()*1000-3600000,'all',config,'fixture-v030','{"buy":{"count":0},"sell":{"count":1,"min":12,"max":12,"mean":12,"median":12}}',1,0,1
FROM rules WHERE id='new-low';
INSERT OR REPLACE INTO low_watch_state(rule_id,initial_price,current_price,lowest_price,previous_low,initialized_at,broken_at,break_count,checked_at)
VALUES('new-low',24,26,12,18,unixepoch()*1000-7200000,unixepoch()*1000-3600000,2,unixepoch()*1000-3600000);
INSERT INTO low_price_events(rule_id,rule_revision,slug,order_id,initial_price,previous_low,new_low,collected_at)
VALUES('new-low',1,'rolling_guard','fixture-low-b',24,18,12,unixepoch()*1000-3600000);
INSERT INTO low_price_events(rule_id,rule_revision,slug,order_id,initial_price,previous_low,new_low,collected_at)
VALUES('new-low',1,'rolling_guard','fixture-low-a',24,24,18,unixepoch()*1000-7200000);
INSERT INTO notifications(rule_id,order_id,text,destination,state,attempts,created_at,updated_at,next_attempt,expires_at,message_id,rule_revision,low_event_id,price,item_slug)
SELECT rule_id,order_id,CASE new_low WHEN 12 THEN 'fixture-pending' ELSE 'fixture-sent' END,
       'DESTINATION_HASH',CASE new_low WHEN 12 THEN 'queued' ELSE 'sent' END,
       1,collected_at,collected_at,unixepoch()*1000+86400000,unixepoch()*1000+172800000,
       CASE new_low WHEN 18 THEN 19000 END,rule_revision,id,new_low,slug
FROM low_price_events WHERE order_id IN ('fixture-low-a','fixture-low-b');
INSERT INTO bot_preferences(bot,user_id,body)
VALUES('987654321',42,'{"Version":1,"Locale":"en","Zone":"Asia/Taipei","Watch":["interval=23s"]}');
INSERT INTO bot_navigation(bot,user_id,chat_id,message_id,generation)
VALUES('987654321',42,42,1234,'fixture-nav-generation');
INSERT INTO bot_collections(bot,user_id,kind,entry,body,updated_at)
VALUES('987654321',42,'favorite','rolling_guard','{}',unixepoch()*1000);
COMMIT;
