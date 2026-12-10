-- Deterministic data and relative timestamps keep history inside retention.
.bail on
.timeout 5000
PRAGMA foreign_keys=ON;
BEGIN IMMEDIATE;

WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<99)
INSERT INTO rules(id,config,policy,active,revision,created_at)
SELECT printf('scale-%03d',i),json_set(config,'$.ID',printf('scale-%03d',i)),policy,0,3,created_at
FROM n CROSS JOIN (SELECT config,policy,created_at FROM rules WHERE id='threshold');

WITH RECURSIVE series(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM series WHERE i<11),
slots(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM slots WHERE n<8639)
INSERT INTO price_samples(series,collected_at,price,listings,api_version,observation_source)
SELECT printf('v2/scale-%02d/all/pc/true/sell/ingame/1/-/-/-/-/""/1',i),
       unixepoch()*1000-7776000000+n*900000,CASE WHEN n%11!=0 THEN 40+i+n%31 END,
       CASE WHEN n%11!=0 THEN 3 ELSE 0 END,'fixture-v060',CASE WHEN n%5=0 THEN 'manual' ELSE 'scheduled' END
FROM series CROSS JOIN slots;

WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<9999),
rows AS (
    SELECT i,(i/100)%5 AS step,
           json_object('ItemID',printf('scale-%02d',i%100),'Slug','','Rank',NULL,'Charges',NULL,'AmberStars',NULL,'CyanStars',NULL,'Subtype','') AS k
    FROM n
)
INSERT INTO trades(id,bot,user_id,position_key,item,kind,quantity,platinum,traded_at,recorded_at,revision)
SELECT printf('scale-trade-%05d',i),'987654321',42,k,json_set(k,'$.Slug',printf('scale-%02d',i%100)),
       CASE step WHEN 0 THEN 'buy' WHEN 1 THEN 'opening' WHEN 4 THEN 'remove' ELSE 'sell' END,
       CASE step WHEN 0 THEN 3 WHEN 4 THEN 1 ELSE 2 END,
       CASE step WHEN 0 THEN 7 WHEN 2 THEN 12 WHEN 3 THEN 5 END,
       unixepoch()*1000-7710000000+i*1000,unixepoch()*1000,CASE i WHEN 0 THEN 2 ELSE 1 END
FROM rows ORDER BY i;

INSERT INTO trade_corrections(trade_seq,revision,corrected_at,previous)
SELECT seq,1,recorded_at,json_object('ID',id,'Item',json(item),'Kind','buy','Quantity',3,'Platinum',6,'Revision',1)
FROM trades WHERE id='scale-trade-00000';
INSERT INTO digest_preferences(bot,user_id,cadence,zone,minute,pool,enabled,revision)
VALUES('987654321',42,'weekly','Asia/Taipei',550,'favorite',0,3);

INSERT INTO digest_deliveries(bot,user_id,period,preference_revision,text,generated_at,state,attempts,next_attempt,expires_at,updated_at,message_id)
VALUES('987654321',42,'fixture-v060',3,'stored digest',unixepoch()*1000-60000,'sent',1,0,unixepoch()*1000+86400000,unixepoch()*1000-60000,19003);

COMMIT;
