-- Extend the common fixture after the official v0.5.5 binary creates Schema 6.
.bail on
.timeout 5000
PRAGMA foreign_keys=ON;
BEGIN IMMEDIATE;

UPDATE rules SET config=json_set(config,'$.Execution','hybrid','$.Priority',2) WHERE id='new-high';
INSERT INTO rule_observations(rule_id,scheduled_at,event_at,event_source)
VALUES ('new-high',unixepoch()*1000-7200000,unixepoch()*1000-3600000,'realtime');

INSERT INTO price_samples(series,collected_at,price,listings,api_version,observation_source)
VALUES ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-14400000,51,3,'fixture-v055','scheduled'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-12600000,53,2,'fixture-v055','manual'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-10800000,40,1,'fixture-v055','realtime'),
       ('v2/rolling_guard/all/pc/true/sell/ingame/1/-/-/-/-/""/1',unixepoch()*1000-9000000,42,2,'fixture-v055','reconciliation');

UPDATE low_price_events SET observation_source='realtime' WHERE order_id='fixture-low-a';
UPDATE notifications SET observation_source='realtime' WHERE text='fixture-sent';
UPDATE price_events SET observation_source='reconciliation' WHERE summary='fixture-high-event';
UPDATE notifications SET observation_source='reconciliation' WHERE text='fixture-high-event';
COMMIT;
