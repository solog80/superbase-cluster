-- 038_whatsapp_pitch_flow.sql
-- State for guided WhatsApp pitch creation and inbound webhook dedupe.
begin;

create table if not exists public.whatsapp_pitch_sessions (
  reporter_id text primary key,
  phone       text not null,
  chat_id     text,
  step        text not null default 'title'
              check (step in ('title', 'platforms', 'brief')),
  title       text,
  platforms   text[] not null default '{}',
  expires_at  timestamptz not null,
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now()
);

create index if not exists whatsapp_pitch_sessions_expiry_idx
  on public.whatsapp_pitch_sessions (expires_at);

drop trigger if exists whatsapp_pitch_sessions_set_updated_at on public.whatsapp_pitch_sessions;
create trigger whatsapp_pitch_sessions_set_updated_at
  before update on public.whatsapp_pitch_sessions
  for each row execute function public.set_updated_at();

create table if not exists public.whatsapp_inbound_events (
  message_id  text primary key,
  reporter_id text,
  created_at  timestamptz not null default now()
);

alter table public.whatsapp_pitch_sessions enable row level security;
drop policy if exists whatsapp_pitch_sessions_service_all on public.whatsapp_pitch_sessions;
create policy whatsapp_pitch_sessions_service_all on public.whatsapp_pitch_sessions
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_pitch_sessions to service_role;

alter table public.whatsapp_inbound_events enable row level security;
drop policy if exists whatsapp_inbound_events_service_all on public.whatsapp_inbound_events;
create policy whatsapp_inbound_events_service_all on public.whatsapp_inbound_events
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_inbound_events to service_role;

notify pgrst, 'reload schema';
commit;
