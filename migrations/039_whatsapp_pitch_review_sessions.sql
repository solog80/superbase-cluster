-- 039_whatsapp_pitch_review_sessions.sql
-- State for a staff member who replied DENIED and is now sending the reason.
begin;

create table if not exists public.whatsapp_pitch_review_sessions (
  staff_id   text primary key,
  phone      text not null,
  pitch_id   uuid not null references public.pitches(id) on delete cascade,
  expires_at timestamptz not null,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);

create index if not exists whatsapp_pitch_review_sessions_expiry_idx
  on public.whatsapp_pitch_review_sessions (expires_at);

drop trigger if exists whatsapp_pitch_review_sessions_set_updated_at on public.whatsapp_pitch_review_sessions;
create trigger whatsapp_pitch_review_sessions_set_updated_at
  before update on public.whatsapp_pitch_review_sessions
  for each row execute function public.set_updated_at();

alter table public.whatsapp_pitch_review_sessions enable row level security;
drop policy if exists whatsapp_pitch_review_sessions_service_all on public.whatsapp_pitch_review_sessions;
create policy whatsapp_pitch_review_sessions_service_all on public.whatsapp_pitch_review_sessions
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_pitch_review_sessions to service_role;

notify pgrst, 'reload schema';
commit;
