-- One consistent read. Aggregate in PostgreSQL so the API never fetches raw events.
WITH samples AS MATERIALIZED (
  SELECT * FROM delivery_samples WHERE observed_at >= date_trunc('hour',now()) - interval '23 hours'
), signals AS (
  SELECT *, lag(outcome) OVER w AS previous, lag(observed_at) OVER w AS prior
  FROM samples WHERE outcome <> 'local'
  WINDOW w AS (PARTITION BY host ORDER BY observed_at, slot)
), changes AS (
  SELECT *, CASE
    WHEN outcome='sent' AND previous <> 'sent' THEN 'Recovered'
    WHEN outcome='unreachable' AND previous='unreachable' AND observed_at-prior <= interval '5 minutes' THEN 'Possible outage'
    WHEN outcome='unreachable' THEN 'Delivery failed'
    WHEN outcome='rejected' THEN 'Rejected' END AS kind
  FROM signals
), latest AS (
  SELECT DISTINCT ON(host) * FROM changes ORDER BY host, observed_at DESC, slot DESC
), hours AS (
  SELECT extract(epoch FROM h)::bigint AS start,
    count(*) FILTER (WHERE outcome='sent') AS sent,
    count(*) FILTER (WHERE outcome<>'sent') AS failed
  FROM generate_series(date_trunc('hour',now()) - interval '23 hours',date_trunc('hour',now()),interval '1 hour') h
  LEFT JOIN samples ON date_trunc('hour',observed_at)=h GROUP BY h ORDER BY h
), peers AS (
  SELECT host, extract(epoch FROM observed_at)*1000 AS stamp, CASE
    WHEN observed_at < now()-interval '15 minutes' THEN 'Stale'
    WHEN outcome='sent' THEN 'Healthy'
    WHEN kind='Possible outage' THEN kind ELSE 'Degraded' END AS state
  FROM latest ORDER BY observed_at DESC LIMIT 16
), incidents AS (
  SELECT host, kind, (extract(epoch FROM observed_at)*1000)::bigint AS at
  FROM changes WHERE kind IS NOT NULL ORDER BY observed_at DESC LIMIT 12
)
SELECT json_build_object(
 'at',(extract(epoch FROM now())*1000)::bigint,
 'backlog',count(*) FILTER(WHERE next_retry_at IS NOT NULL AND retry_count<$1),
 'retrying',count(*) FILTER(WHERE next_retry_at IS NOT NULL AND retry_count BETWEEN 1 AND $1-1),
 'exhausted',count(*) FILTER(WHERE last_error LIKE 'attempts exhausted:%' OR (next_retry_at IS NOT NULL AND retry_count >= $1)),
 'stopped',count(*) FILTER(WHERE next_retry_at IS NULL AND coalesce(last_error,'') NOT LIKE 'attempts exhausted:%'),
 'sent_minute',(SELECT count(*) FROM samples WHERE outcome='sent' AND observed_at>now()-interval '1 minute'),
 'latency_ms',(SELECT coalesce(round(avg(duration_ms)),0) FROM samples WHERE outcome='sent'),
 'delivered',(SELECT count(*) FROM samples WHERE outcome='sent'),
 'limited',(SELECT count(*)=8192 FROM samples),
 'hours',(SELECT json_agg(hours ORDER BY start) FROM hours),
 'peers',(SELECT json_agg(json_build_object('host',host,'at',stamp::bigint,'state',state) ORDER BY stamp DESC) FROM peers),
 'incidents',(SELECT json_agg(incidents ORDER BY at DESC) FROM incidents)
) FROM outbox_activities WHERE source_post_id IS NOT NULL AND status IN ('pending','failed')
