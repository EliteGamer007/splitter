-- Run as one transaction. The compatibility view keeps existing senders,
-- the inspector and the suspended peer's older client on the same contract.
SET LOCAL lock_timeout = '4s';
-- step
CREATE TABLE outbox_payloads (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    body jsonb NOT NULL
);
-- step
CREATE INDEX outbox_payload_lookup ON outbox_payloads USING hash (body);
-- step
CREATE TABLE outbox_deliveries (
    LIKE outbox_activities INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
    payload_id bigint NOT NULL REFERENCES outbox_payloads(id)
);
-- step
ALTER TABLE outbox_deliveries DROP COLUMN payload;
-- step
-- Group by exact representation, preserving numeric formatting too.
INSERT INTO outbox_payloads(body)
SELECT DISTINCT ON (payload::text COLLATE "C") payload
FROM outbox_activities;
-- step
INSERT INTO outbox_deliveries
    (id,activity_type,payload_id,target_inbox,status,retry_count,created_at,
     next_retry_at,last_attempt_at,last_error,source_post_id,source_reply_id)
SELECT o.id,o.activity_type,p.id,o.target_inbox,o.status,o.retry_count,o.created_at,
       o.next_retry_at,o.last_attempt_at,o.last_error,o.source_post_id,o.source_reply_id
FROM outbox_activities o JOIN outbox_payloads p ON p.body=o.payload
AND p.body::text=o.payload::text;
-- step
ALTER TABLE outbox_deliveries ADD PRIMARY KEY(id);
-- step
CREATE INDEX delivery_status_idx ON outbox_deliveries(status);
-- step
CREATE INDEX delivery_retry_idx ON outbox_deliveries(next_retry_at)
WHERE status IN ('pending','failed');
-- step
CREATE INDEX public_delivery_due_idx ON outbox_deliveries(next_retry_at,created_at)
WHERE source_post_id IS NOT NULL AND status IN ('pending','failed') AND next_retry_at IS NOT NULL;
-- step
CREATE TRIGGER public_delivery_sample AFTER UPDATE OF status ON outbox_deliveries
FOR EACH ROW WHEN (NEW.source_post_id IS NOT NULL AND NEW.last_attempt_at IS NOT NULL
AND NEW.status IN ('sent','failed') AND OLD.status IN ('pending','failed'))
EXECUTE FUNCTION record_public_attempt();
-- step
ANALYZE outbox_deliveries;
-- step
ANALYZE outbox_payloads;
-- step
CREATE FUNCTION store_outbox_delivery() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    ref bigint;
BEGIN
    -- Serialize identical first inserts. The full comparison resolves hash collisions.
    PERFORM pg_advisory_xact_lock(827416016,hashtext(NEW.payload::text));
    SELECT id INTO ref FROM outbox_payloads
      WHERE body=NEW.payload AND body::text=NEW.payload::text LIMIT 1;
    IF NOT FOUND THEN
        INSERT INTO outbox_payloads(body) VALUES(NEW.payload) RETURNING id INTO ref;
    END IF;
    INSERT INTO outbox_deliveries
      (id,activity_type,payload_id,target_inbox,status,retry_count,created_at,
       next_retry_at,last_attempt_at,last_error,source_post_id,source_reply_id)
    VALUES(NEW.id,NEW.activity_type,ref,NEW.target_inbox,NEW.status,NEW.retry_count,NEW.created_at,
           NEW.next_retry_at,NEW.last_attempt_at,NEW.last_error,NEW.source_post_id,NEW.source_reply_id);
    RETURN NEW;
END;
$$;
-- step
-- Allow reads until the final swap. Concurrent modifications fail validation.
LOCK TABLE outbox_activities IN SHARE MODE;
-- step
DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_class WHERE oid='outbox_activities'::regclass
               AND (relrowsecurity OR relacl IS NOT NULL))
       OR EXISTS (SELECT FROM pg_trigger WHERE tgrelid='outbox_activities'::regclass
                  AND tgname <> 'public_delivery_sample')
       OR (SELECT count(*) FROM pg_attribute WHERE attrelid='outbox_activities'::regclass
           AND attnum>0 AND NOT attisdropped) <> 12 THEN
        RAISE EXCEPTION 'Unexpected outbox schema';
    END IF;
    IF EXISTS (
        SELECT FROM outbox_activities o FULL JOIN outbox_deliveries d ON d.id=o.id
        LEFT JOIN outbox_payloads p ON p.id=d.payload_id
        WHERE ROW(o.id,o.activity_type,o.target_inbox,o.status,o.retry_count,o.created_at,
                  o.next_retry_at,o.last_attempt_at,o.last_error,o.source_post_id,o.source_reply_id,o.payload)
        IS DISTINCT FROM
              ROW(d.id,d.activity_type,d.target_inbox,d.status,d.retry_count,d.created_at,
                  d.next_retry_at,d.last_attempt_at,d.last_error,d.source_post_id,d.source_reply_id,p.body)
    ) THEN
        RAISE EXCEPTION 'Delivery reconstruction mismatch';
    END IF;
END $$;
-- step
ALTER TABLE outbox_activities RENAME TO verified_outbox_original;
-- step
CREATE VIEW outbox_activities AS
SELECT id,activity_type,(SELECT body FROM outbox_payloads WHERE id=d.payload_id) AS payload,
       target_inbox,status,retry_count,created_at,next_retry_at,last_attempt_at,
       last_error,source_post_id,source_reply_id
FROM outbox_deliveries d;
-- step
ALTER VIEW outbox_activities ALTER COLUMN id SET DEFAULT uuid_generate_v4();
-- step
ALTER VIEW outbox_activities ALTER COLUMN retry_count SET DEFAULT 0;
-- step
ALTER VIEW outbox_activities ALTER COLUMN created_at SET DEFAULT now();
-- step
CREATE TRIGGER write_delivery INSTEAD OF INSERT ON outbox_activities
FOR EACH ROW EXECUTE FUNCTION store_outbox_delivery();
-- step
-- RESTRICT makes any unexpected dependency roll back the entire swap.
DROP TABLE verified_outbox_original RESTRICT;
