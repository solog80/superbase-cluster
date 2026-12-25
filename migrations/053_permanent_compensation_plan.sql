-- Permanent staff are salaried reporters: they can be assigned and file stories,
-- but do not receive per-story earnings statements.
begin;

alter table public.compensation_plans
  drop constraint if exists compensation_plans_plan_type_check;

alter table public.compensation_plans
  add constraint compensation_plans_plan_type_check
  check (plan_type in ('per_story', 'threshold', 'permanent'));

insert into public.compensation_plans (
  name, plan_type, monthly_base_stories, base_amount,
  tv_rate, radio_rate, website_rate, social_rate, live_tv_rate, live_radio_rate,
  quota_basis, threshold_fallback, currency
)
select
  'Permanent staff', 'permanent', 0, 0,
  0, 0, 0, 0, 0, 0,
  'count', false, 'UGX'
where not exists (
  select 1 from public.compensation_plans where plan_type = 'permanent'
);

notify pgrst, 'reload schema';

commit;
