-- Live TV / Live Radio stories ask which show/program the broadcast was for,
-- instead of requiring recorded video/audio media.
begin;

alter table public.whatsapp_story_sessions
  drop constraint if exists whatsapp_story_sessions_step_check;

alter table public.whatsapp_story_sessions
  add constraint whatsapp_story_sessions_step_check
  check (step in ('pitch','title','platforms','program','script','article','media','confirm'));

notify pgrst, 'reload schema';

commit;
