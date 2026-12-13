-- 022_filing_platforms.sql
-- Add Website and Social media as story filing platforms.
-- Applied after 021_payouts.sql on the Supabase primary (us1).

begin;

alter table public.story_filings drop constraint if exists story_filings_platform_check;
alter table public.story_filings add constraint story_filings_platform_check
  check (platform in ('tv', 'radio', 'website', 'social'));

alter table public.reporters
  add column if not exists default_website_weight numeric(4,2) not null default 1.00
    check (default_website_weight >= 0),
  add column if not exists default_social_weight numeric(4,2) not null default 1.00
    check (default_social_weight >= 0);

alter table public.compensation_plans
  add column if not exists website_rate numeric(12,2) not null default 0,
  add column if not exists social_rate numeric(12,2) not null default 0;

alter table public.payout_statements
  add column if not exists website_count int not null default 0,
  add column if not exists social_count int not null default 0;

notify pgrst, 'reload schema';
commit;
