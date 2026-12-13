-- 021_payouts.sql
-- Monthly payout rules for reporter stories.
-- Applied after 020_story_archive.sql on the Supabase primary (us1).
--
-- Rules:
--   * Per-story plans: TV 10,000 UGX / Radio 5,000 UGX per verified filing.
--   * Threshold plans (senior presenters): if the month's quota basis reaches
--     the threshold (default 60 stories), pay the plan's base_amount; otherwise
--     fall back to per-story pay (threshold_fallback = true).
--   * quota_basis = 'count' (stories) or 'weight' (weighted filings).
--   * Only verified filings attached to a CLOSED daily audit count.

begin;

alter table public.compensation_plans
  add column if not exists plan_type text not null default 'per_story'
    check (plan_type in ('per_story', 'threshold')),
  add column if not exists tv_rate numeric(12,2) not null default 10000,
  add column if not exists radio_rate numeric(12,2) not null default 5000,
  add column if not exists quota_basis text not null default 'count'
    check (quota_basis in ('count', 'weight')),
  add column if not exists threshold_fallback boolean not null default true;

alter table public.reporters
  add column if not exists plan_id uuid references public.compensation_plans(id);

alter table public.payout_statements
  add column if not exists tv_count int not null default 0,
  add column if not exists radio_count int not null default 0,
  add column if not exists plan_type text,
  add column if not exists quota_basis text,
  add column if not exists quota_value numeric(8,2) not null default 0,
  add column if not exists threshold_met boolean not null default false,
  add column if not exists plan_name text,
  add column if not exists breakdown jsonb not null default '{}'::jsonb,
  add column if not exists generated_at timestamptz;

create index if not exists payout_statements_reporter_period_idx
  on public.payout_statements (reporter_id, period_start desc);

-- Seed the two plans used by the newsroom.
insert into public.compensation_plans
  (name, plan_type, monthly_base_stories, tv_rate, radio_rate, quota_basis, threshold_fallback, base_amount, currency)
select 'Standard per-story', 'per_story', 60, 10000, 5000, 'count', true, 0, 'UGX'
where not exists (select 1 from public.compensation_plans where name = 'Standard per-story');

insert into public.compensation_plans
  (name, plan_type, monthly_base_stories, tv_rate, radio_rate, quota_basis, threshold_fallback, base_amount, currency)
select 'Senior threshold', 'threshold', 60, 10000, 5000, 'count', true, 0, 'UGX'
where not exists (select 1 from public.compensation_plans where name = 'Senior threshold');

-- Existing reporters default to the standard plan until an admin assigns another.
update public.reporters r
   set plan_id = (select id from public.compensation_plans where name = 'Standard per-story' limit 1)
 where r.plan_id is null;

notify pgrst, 'reload schema';
commit;
