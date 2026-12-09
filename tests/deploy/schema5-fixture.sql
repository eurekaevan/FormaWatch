-- Extend the common fixture after the official v0.4.0 binary creates Schema 5.
.bail on
.timeout 5000
PRAGMA foreign_keys=ON;
BEGIN IMMEDIATE;
WITH strategies(id, mode, side, revision) AS (
    VALUES ('new-high','new_high','buy',7), ('rolling-low','rolling_low','sell',8), ('smart-low','smart_low','sell',9)
)
INSERT INTO rules(id,config,policy,active,revision,created_at,strategy_since)
SELECT s.id,json_set(r.config,'$.ID',s.id,'$.Mode',s.mode,'$.Side',s.side,'$.Target',0,'$.Enabled',json('false')),
       '',0,s.revision,unixepoch()*1000-172800000,unixepoch()*1000-172800000
FROM rules r CROSS JOIN strategies s WHERE r.id='threshold';

INSERT INTO strategy_state(rule_id,collected_at,valid_at,current_price,baseline,anomaly_price,sample_count,covered_ms,sufficient)
VALUES ('new-high',unixepoch()*1000-3600000,unixepoch()*1000-3600000,70,85,0,0,0,1),
       ('rolling-low',unixepoch()*1000-3600000,unixepoch()*1000-3600000,37,41,0,38,43200000,1),
       ('smart-low',unixepoch()*1000-3600000,unixepoch()*1000-3600000,35,50,35,52,86400000,1);

INSERT INTO price_samples(series,collected_at,price,listings,api_version)
VALUES ('v2/rolling_guard/all/pc/true/buy/ingame/1/-/-/-/-/""/1',unixepoch()*1000-3600000,70,2,'fixture-v040'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-3600000,35,3,'fixture-v040'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-86400000,50,2,'fixture-v040'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-172800000,51,4,'fixture-v040');

INSERT INTO price_events(rule_id,rule_revision,strategy,slug,series,collected_at,price,baseline,statistics,sample_count,covered_ms,reason,summary,delivery_status)
VALUES ('new-high',7,'new_high','rolling_guard','v2/rolling_guard/all/pc/true/buy/ingame/1/-/-/-/-/""/1',unixepoch()*1000-7200000,85,80,'{}',0,0,'higher_bid','fixture-high-event','sent'),
       ('smart-low',9,'smart_low','rolling_guard','v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-3600000,35,50,'{"P10":41}',52,86400000,'entered_discount_zone','fixture-smart-event','queued');

INSERT INTO notifications(rule_id,text,destination,state,attempts,created_at,updated_at,next_attempt,expires_at,message_id,rule_revision,price,item_slug,price_event_id)
SELECT rule_id,summary,'DESTINATION_HASH',delivery_status,1,collected_at,collected_at,unixepoch()*1000+86400000,
       0,CASE WHEN delivery_status='sent' THEN 19001 END,rule_revision,price,slug,id
FROM price_events WHERE summary IN ('fixture-high-event','fixture-smart-event');

INSERT INTO bot_offsets(bot,next_id,updated_at) VALUES('987654321',7242,unixepoch()*1000)
    ON CONFLICT(bot) DO UPDATE SET next_id=excluded.next_id,updated_at=excluded.updated_at;
INSERT INTO bot_collections(bot,user_id,kind,entry,body,updated_at)
VALUES('987654321',42,'search','rolling guard','Rolling Guard',unixepoch()*1000);
COMMIT;
