-- 018_reporter_stories.sql
-- Reporter story submissions, editorial audit, and monthly payout ledger.
-- Applied on the Supabase primary (us1). Internal payroll data: service_role only.
--
-- Flow:
--   reporter files a story (script + mp4/mp3 media) targeted at TV and/or Radio.
--   Each platform target is a story_filing with a configurable weight.
--   An editor verifies each filing, then closes a daily_audit (locks the day).
--   verified filings + closed audits = the month's countable weight.

begin;

-- ─────────────────────────── Reporters ────────────────────────────
create table if not exists public.reporters (
  id                  text primary key,               -- Firebase uid / users.id
  full_name           text not null default '',
  email               text,
  employee_code       text unique,
  phone               text,
  active              boolean not null default true,
  default_tv_weight   numeric(4,2) not null default 1.00 check (default_tv_weight >= 0),
  default_radio_weight numeric(4,2) not null default 1.00 check (default_radio_weight >= 0),
  start_date          date,
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now()
);

create table if not exists public.compensation_plans (
  id                     uuid primary key default gen_random_uuid(),
  name                   text not null,
  monthly_base_stories   int not null default 60 check (monthly_base_stories >= 0),
  base_amount            numeric(12,2) not null default 0,
  per_weight_rate        numeric(12,2) not null default 0,
  currency               text not null default 'UGX',
  effective_from         date not null default current_date,
  effective_to           date,
  created_at             timestamptz not null default now()
);

create table if not exists public.reporter_compensation (
  reporter_id  text not null references public.reporters(id) on delete cascade,
  plan_id        uuid not null references public.compensation_plans(id) on delete restrict,
  effective_from date not null default current_date,
  primary key (reporter_id, effective_from)
);

-- ───────────────────────────── Stories ──────────────────────────────
create table if not exists public.stories (
  id             uuid primary key default gen_random_uuid(),
  reporter_id  text not null references public.reporters(id) on delete cascade,
  title          text not null,
  summary        text,
  script_html    text,
  story_date     date not null default current_date,
  program        text,
  status         text not null default 'draft'
                 check (status in ('draft', 'submitted', 'changes_requested', 'verified', 'rejected', 'withdrawn')),
  submitted_at   timestamptz,
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now()
);

create index if not exists stories_reporter_date_idx
  on public.stories (reporter_id, story_date desc);
create index if not exists stories_status_idx
  on public.stories (status);

-- One row per platform the story is filed to. This is the unit that is reviewed,
-- weighted, counted, and attached to the daily audit.
create table if not exists public.story_filings (
  id              uuid primary key default gen_random_uuid(),
  story_id        uuid not null references public.stories(id) on delete cascade,
  platform        text not null check (platform in ('tv', 'radio')),
  weight          numeric(4,2) not null default 1.00 check (weight >= 0),
  status          text not null default 'pending'
                  check (status in ('pending', 'verified', 'rejected', 'changes_requested')),
  submitted_at    timestamptz,
  reviewed_by     text,
  reviewed_at     timestamptz,
  review_note     text,
  daily_audit_id  uuid,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  unique (story_id, platform)
);

create index if not exists story_filings_story_idx on public.story_filings (story_id);
create index if not exists story_filings_audit_idx on public.story_filings (daily_audit_id);
create index if not exists story_filings_status_idx on public.story_filings (status);

create table if not exists public.story_media (
  id             uuid primary key default gen_random_uuid(),
  story_id       uuid not null references public.stories(id) on delete cascade,
  kind           text not null check (kind in ('video', 'audio', 'image', 'document')),
  provider       text not null default 'qnap_minio',
  storage_key    text not null,
  playback_url   text,
  thumbnail_url  text,
  mime_type      text,
  size_bytes     bigint,
  duration_s     double precision,
  status         text not null default 'ready'
                 check (status in ('uploading', 'processing', 'ready', 'failed')),
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now()
);

create index if not exists story_media_story_idx on public.story_media (story_id, kind);

-- ─────────────────────────── Daily audit ────────────────────────────
create table if not exists public.daily_audits (
  id              uuid primary key default gen_random_uuid(),
  reporter_id   text not null references public.reporters(id) on delete cascade,
  audit_date      date not null,
  status          text not null default 'open' check (status in ('open', 'closed')),
  verified_count  int not null default 0,
  verified_weight numeric(8,2) not null default 0,
  closed_by       text,
  closed_at       timestamptz,
  notes           text,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  unique (reporter_id, audit_date)
);

create index if not exists daily_audits_date_idx
  on public.daily_audits (audit_date desc, status);

-- ────────────────────────── Audit trail ─────────────────────────────
create table if not exists public.audit_events (
  id           bigint generated always as identity primary key,
  entity_type  text not null
               check (entity_type in ('story', 'filing', 'audit', 'statement', 'reporter')),
  entity_id    text not null,
  action       text not null,
  actor_id     text,
  from_status  text,
  to_status    text,
  note         text,
  metadata     jsonb not null default '{}'::jsonb,
  created_at   timestamptz not null default now()
);

create index if not exists audit_events_entity_idx
  on public.audit_events (entity_type, entity_id, created_at desc);
create index if not exists audit_events_actor_idx
  on public.audit_events (actor_id, created_at desc);

-- ────────────────────────── Payout statements ───────────────────────
create table if not exists public.payout_statements (
  id              uuid primary key default gen_random_uuid(),
  reporter_id   text not null references public.reporters(id) on delete cascade,
  period_start    date not null,
  period_end      date not null,
  plan_id         uuid references public.compensation_plans(id),
  base_stories    int not null default 60,
  verified_count  int not null default 0,
  verified_weight numeric(8,2) not null default 0,
  base_amount     numeric(12,2) not null default 0,
  overage_amount  numeric(12,2) not null default 0,
  total_amount    numeric(12,2) not null default 0,
  currency        text not null default 'UGX',
  status          text not null default 'draft'
                  check (status in ('draft', 'stale', 'approved', 'paid')),
  approved_by     text,
  approved_at     timestamptz,
  created_at      timestamptz not null default now(),
  updated_at      timestamptz not null default now(),
  unique (reporter_id, period_start)
);

create index if not exists payout_statements_period_idx
  on public.payout_statements (period_start desc, status);

-- story_filings.daily_audit_id FK (daily_audits is created above it now).
do $$
begin
  if not exists (select 1 from pg_constraint where conname = 'story_filings_daily_audit_fk') then
    alter table public.story_filings
      add constraint story_filings_daily_audit_fk
      foreign key (daily_audit_id) references public.daily_audits(id) on delete set null;
  end if;
end $$;

-- ───────────────────────────── Triggers ─────────────────────────────
create or replace function public.set_updated_at()
returns trigger language plpgsql as $$
begin
  new.updated_at = now();
  return new;
end $$;

do $$
declare t text;
begin
  foreach t in array array[
    'reporters', 'stories', 'story_filings', 'story_media',
    'daily_audits', 'payout_statements'
  ]
  loop
    execute format('drop trigger if exists %I_set_updated_at on public.%I', t, t);
    execute format(
      'create trigger %I_set_updated_at before update on public.%I
       for each row execute function public.set_updated_at()', t, t
    );
  end loop;
end $$;

-- audit_events is append-only: no updates or deletes.
create or replace function public.audit_events_append_only()
returns trigger language plpgsql as $$
begin
  raise exception 'audit_events is append-only';
end $$;

drop trigger if exists audit_events_no_update on public.audit_events;
create trigger audit_events_no_update
  before update or delete on public.audit_events
  for each row execute function public.audit_events_append_only();

-- Once a filing is attached to a CLOSED daily audit, its status/weight/audit link
-- cannot change unless the reopen path sets app.allow_audit_unlock = 'on'.
create or replace function public.enforce_daily_audit_lock()
returns trigger language plpgsql as $$
declare audit_closed boolean;
begin
  if old.daily_audit_id is not null then
    select (status = 'closed') into audit_closed
      from public.daily_audits where id = old.daily_audit_id;

    if coalesce(audit_closed, false)
       and current_setting('app.allow_audit_unlock', true) is distinct from 'on' then
      if new.status is distinct from old.status
         or new.weight is distinct from old.weight
         or new.daily_audit_id is distinct from old.daily_audit_id then
        raise exception 'daily audit is locked; reopen it before editing this filing';
      end if;
    end if;
  end if;
  return new;
end $$;

drop trigger if exists story_filings_daily_lock on public.story_filings;
create trigger story_filings_daily_lock
  before update on public.story_filings
  for each row execute function public.enforce_daily_audit_lock();

-- A verified filing attached to a closed audit is payroll evidence; it cannot be
-- deleted (including via a story cascade) unless the audit is reopened.
create or replace function public.prevent_locked_filing_delete()
returns trigger language plpgsql as $$
declare audit_closed boolean;
begin
  if old.daily_audit_id is not null then
    select (status = 'closed') into audit_closed
      from public.daily_audits where id = old.daily_audit_id;
    if coalesce(audit_closed, false)
       and current_setting('app.allow_audit_unlock', true) is distinct from 'on' then
      raise exception 'daily audit is locked; reopen it before deleting this filing';
    end if;
  end if;
  return old;
end $$;

drop trigger if exists story_filings_locked_delete on public.story_filings;
create trigger story_filings_locked_delete
  before delete on public.story_filings
  for each row execute function public.prevent_locked_filing_delete();

-- ─────────────────────── RLS: service role only ─────────────────────
do $$
declare t text;
begin
  foreach t in array array[
    'reporters', 'compensation_plans', 'reporter_compensation',
    'stories', 'story_filings', 'story_media',
    'daily_audits', 'audit_events', 'payout_statements'
  ]
  loop
    execute format('alter table public.%I enable row level security', t);
    execute format('drop policy if exists %I_service_all on public.%I', t, t);
    execute format(
      'create policy %I_service_all on public.%I
       for all to service_role using (true) with check (true)', t, t
    );
    execute format('grant select, insert, update, delete on public.%I to service_role', t);
  end loop;
end $$;

grant usage, select on sequence public.audit_events_id_seq to service_role;

notify pgrst, 'reload schema';

commit;
