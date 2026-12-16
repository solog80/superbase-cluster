-- 047_whatsapp_story_pitch.sql
-- Allows guided WhatsApp story sessions to convert an approved/assigned pitch
-- (via quote-reply FILE/START/@story or a numbered pitch picker).
begin;

alter table public.whatsapp_story_sessions
  add column if not exists pitch_id uuid references public.pitches(id) on delete set null,
  add column if not exists pitch_options jsonb not null default '[]'::jsonb;

alter table public.whatsapp_story_sessions
  drop constraint if exists whatsapp_story_sessions_step_check;

alter table public.whatsapp_story_sessions
  add constraint whatsapp_story_sessions_step_check
  check (step in ('pitch','title','platforms','script','article','media','confirm'));

notify pgrst, 'reload schema';

commit;
