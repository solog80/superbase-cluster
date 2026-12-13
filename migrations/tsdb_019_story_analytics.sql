-- tsdb_019_story_analytics.sql
-- Editorial analytics for the Reporter Story Portal.
-- Run on the TimescaleDB instance (ug/QNAP, 100.116.185.70:55439, db analytics).
--
-- Analytics is NON-AUTHORITATIVE: monthly pay is computed from the Supabase
-- primary. These hypertables/rollups answer "how are the desks performing".

-- ─────────────────────────── Raw events ─────────────────────────────
create table if not exists public.editorial_events (
  event_id                uuid not null,
  occurred_at             timestamptz not null,
  story_id                uuid,
  filing_id               uuid,
  reporter_id           text not null,
  platform                text,
  event_type              text not null,
  actor_id                text,
  weight                  numeric(8,2),
  story_date              date,
  review_latency_seconds  int,
  metadata                jsonb not null default '{}'::jsonb,
  primary key (event_id, occurred_at)
);

select create_hypertable('public.editorial_events', 'occurred_at', if_not_exists => true);

create index if not exists editorial_events_reporter_idx
  on public.editorial_events (reporter_id, occurred_at desc);
create index if not exists editorial_events_type_idx
  on public.editorial_events (event_type, occurred_at desc);
create index if not exists editorial_events_story_idx
  on public.editorial_events (story_id, occurred_at desc);

-- ─────────────────────── Daily rollups per reporter ───────────────
create materialized view if not exists public.reporter_daily_stats
with (timescaledb.continuous) as
select
  time_bucket('1 day', occurred_at) as bucket,
  reporter_id,
  platform,
  count(*) filter (where event_type = 'submitted')          as submissions,
  count(*) filter (where event_type = 'verified')           as verified,
  count(*) filter (where event_type = 'rejected')           as rejected,
  count(*) filter (where event_type = 'changes_requested')  as changes_requested,
  sum(weight) filter (where event_type = 'verified')        as verified_weight
from public.editorial_events
group by bucket, reporter_id, platform
with no data;

-- ─────────────────────── Monthly rollups per reporter ─────────────
create materialized view if not exists public.reporter_monthly_stats
with (timescaledb.continuous) as
select
  time_bucket('1 month', occurred_at) as bucket,
  reporter_id,
  count(*) filter (where event_type = 'submitted')          as submissions,
  count(*) filter (where event_type = 'verified')           as verified,
  count(*) filter (where event_type = 'rejected')           as rejected,
  count(*) filter (where event_type = 'changes_requested')  as changes_requested,
  sum(weight) filter (where event_type = 'verified')        as verified_weight,
  avg(review_latency_seconds) filter (where event_type = 'verified')
                                                            as avg_review_latency_seconds
from public.editorial_events
group by bucket, reporter_id
with no data;

select add_continuous_aggregate_policy(
  'public.reporter_daily_stats',
  start_offset => interval '90 days',
  end_offset   => interval '1 hour',
  schedule_interval => interval '1 hour',
  if_not_exists => true
);

select add_continuous_aggregate_policy(
  'public.reporter_monthly_stats',
  start_offset => interval '365 days',
  end_offset   => interval '1 day',
  schedule_interval => interval '1 day',
  if_not_exists => true
);
