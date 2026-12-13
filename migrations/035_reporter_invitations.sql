-- 035_reporter_invitations.sql
begin;

create table if not exists public.reporter_invitations (
  id                     uuid primary key default gen_random_uuid(),
  email                  text not null,
  token                  text not null unique,
  full_name              text not null,
  phone                  text,
  employee_code          text,
  default_tv_weight      numeric(5,2) not null default 1.00,
  default_radio_weight   numeric(5,2) not null default 0.75,
  default_website_weight numeric(5,2) not null default 0.50,
  default_social_weight  numeric(5,2) not null default 0.25,
  default_live_tv_weight numeric(5,2) not null default 1.00,
  default_live_radio_weight numeric(5,2) not null default 0.75,
  plan_id                uuid references public.compensation_plans(id),
  is_reporter            boolean not null default true,
  joomla_author_id       text,
  joomla_author_name     text,
  invited_by             text,
  expires_at             timestamptz not null,
  claimed_at             timestamptz,
  claimed_uid            text,
  created_at             timestamptz not null default now(),
  updated_at             timestamptz not null default now()
);

create index if not exists reporter_invitations_email_idx
  on public.reporter_invitations (lower(email), created_at desc);
create index if not exists reporter_invitations_pending_idx
  on public.reporter_invitations (expires_at)
  where claimed_at is null;

drop trigger if exists reporter_invitations_set_updated_at on public.reporter_invitations;
create trigger reporter_invitations_set_updated_at
  before update on public.reporter_invitations
  for each row execute function public.set_updated_at();

alter table public.reporter_invitations enable row level security;
drop policy if exists reporter_invitations_service_all on public.reporter_invitations;
create policy reporter_invitations_service_all on public.reporter_invitations
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.reporter_invitations to service_role;

notify pgrst, 'reload schema';
commit;
