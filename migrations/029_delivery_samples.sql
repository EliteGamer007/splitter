-- Fixed-size ring. No payloads, account identifiers, inbox paths or raw errors.
CREATE SEQUENCE IF NOT EXISTS delivery_sample_seq;
CREATE TABLE IF NOT EXISTS delivery_samples (
    slot integer PRIMARY KEY,
    observed_at timestamptz NOT NULL,
    host text NOT NULL,
    outcome text NOT NULL,
    duration_ms integer NOT NULL
);

CREATE OR REPLACE FUNCTION record_public_attempt() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    finished timestamptz := clock_timestamp();
BEGIN
    INSERT INTO delivery_samples (slot, observed_at, host, outcome, duration_ms)
    VALUES (nextval('delivery_sample_seq') % 8192, finished,
        left(lower(split_part(split_part(NEW.target_inbox, '/', 3), '@', -1)), 255),
        CASE WHEN NEW.status = 'sent' THEN 'sent'
             WHEN NEW.last_error ~ '(inbox request failed|inbox HTTP 5[0-9][0-9]|inbox HTTP 408)$' THEN 'unreachable'
             WHEN NEW.last_error LIKE '%inbox HTTP %' THEN 'rejected'
             ELSE 'local' END,
        greatest(0, least(600000, extract(epoch FROM finished - NEW.last_attempt_at) * 1000))::integer)
    ON CONFLICT (slot) DO UPDATE SET observed_at=excluded.observed_at, host=excluded.host,
        outcome=excluded.outcome, duration_ms=excluded.duration_ms;
    RETURN NEW;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'Delivery sample skipped (%)', SQLSTATE;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER public_delivery_sample
AFTER UPDATE OF status ON outbox_activities FOR EACH ROW
WHEN (NEW.source_post_id IS NOT NULL AND NEW.last_attempt_at IS NOT NULL
      AND NEW.status IN ('sent','failed') AND OLD.status IN ('pending','failed'))
EXECUTE FUNCTION record_public_attempt();
