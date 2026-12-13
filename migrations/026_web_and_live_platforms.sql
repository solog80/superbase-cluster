-- 026_web_and_live_platforms.sql
-- Auto-linked website publications + Live TV / Live Radio filing platforms.
-- Applied after 025_active_reporters.sql on the Supabase primary (us1).

begin;

-- ── Live TV / Live Radio platforms ─────────────────────────────────
alter table public.story_filings drop constraint if exists story_filings_platform_check;
alter table public.story_filings add constraint story_filings_platform_check
  check (platform in ('tv', 'radio', 'website', 'social', 'live_tv', 'live_radio'));

alter table public.reporters
  add column if not exists default_live_tv_weight numeric(4,2) not null default 1.00
    check (default_live_tv_weight >= 0),
  add column if not exists default_live_radio_weight numeric(4,2) not null default 0.75
    check (default_live_radio_weight >= 0);

alter table public.compensation_plans
  add column if not exists live_tv_rate numeric(12,2) not null default 0,
  add column if not exists live_radio_rate numeric(12,2) not null default 0;

alter table public.payout_statements
  add column if not exists live_tv_count int not null default 0,
  add column if not exists live_radio_count int not null default 0;

-- ── Link a Story Desk story to its public web article ──────────────
alter table public.stories
  add column if not exists external_source text,
  add column if not exists external_id text,
  add column if not exists external_url text;

create unique index if not exists stories_external_uk
  on public.stories (external_source, external_id)
  where external_source is not null and external_id is not null;

notify pgrst, 'reload schema';
commit;
