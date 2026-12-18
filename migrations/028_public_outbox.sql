-- Null source IDs distinguish legacy activities from new public writes. Never
-- backfill old inboxes: doing so could replay historical messages.
ALTER TABLE outbox_activities
    ADD COLUMN IF NOT EXISTS source_post_id UUID,
    ADD COLUMN IF NOT EXISTS source_reply_id UUID;
CREATE INDEX IF NOT EXISTS idx_public_delivery_due
    ON outbox_activities(next_retry_at, created_at)
    WHERE source_post_id IS NOT NULL AND status IN ('pending','failed') AND next_retry_at IS NOT NULL;
