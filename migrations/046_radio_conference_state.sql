-- 046_radio_conference_state.sql
-- Single-row live snapshot per Asterisk ConfBridge room, written by the primary
-- (us1) Dart BFF from AMI events and broadcast via Supabase Realtime so the
-- admin radio studio dashboard needs zero Vercel polling.
begin;

create table if not exists public.radio_conference_state (
  conference     text primary key,
  comrex_in_room boolean not null default false,
  participants   jsonb not null default '[]'::jsonb,
  updated_at     timestamptz not null default now()
);

drop trigger if exists radio_conference_state_set_updated_at on public.radio_conference_state;
create trigger radio_conference_state_set_updated_at
  before update on public.radio_conference_state
  for each row execute function public.set_updated_at();

alter table public.radio_conference_state enable row level security;

drop policy if exists radio_conference_state_service_all on public.radio_conference_state;
create policy radio_conference_state_service_all on public.radio_conference_state
  for all to service_role using (true) with check (true);

drop policy if exists radio_conference_state_public_read on public.radio_conference_state;
create policy radio_conference_state_public_read on public.radio_conference_state
  for select to anon, authenticated using (true);

grant select, insert, update, delete on public.radio_conference_state to service_role;
grant select on public.radio_conference_state to anon, authenticated;

do $$
begin
  if not exists (
    select 1
    from pg_publication_tables
    where pubname = 'supabase_realtime'
      and schemaname = 'public'
      and tablename = 'radio_conference_state'
  ) then
    alter publication supabase_realtime add table public.radio_conference_state;
  end if;
end $$;

notify pgrst, 'reload schema';

commit;
