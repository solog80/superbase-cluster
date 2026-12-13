-- 040_whatsapp_pitch_assign.sql
-- Staff guided-pitch assignment and brief persistence.
begin;

alter table public.whatsapp_pitch_sessions
  add column if not exists brief text,
  add column if not exists assignee_id text,
  add column if not exists assignee_name text,
  add column if not exists assignee_options jsonb not null default '[]'::jsonb;

alter table public.whatsapp_pitch_sessions
  drop constraint if exists whatsapp_pitch_sessions_step_check;
alter table public.whatsapp_pitch_sessions
  add constraint whatsapp_pitch_sessions_step_check
  check (step in ('title', 'platforms', 'brief', 'assignee', 'assignee_pick'));

notify pgrst, 'reload schema';
commit;
