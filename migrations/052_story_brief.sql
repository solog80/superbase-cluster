-- Keep the pitch brief with the story separately from the script. Live TV/Radio
-- stories use this as Brief / Notes and do not require a script.
begin;

alter table public.stories
  add column if not exists brief text not null default '';

notify pgrst, 'reload schema';

commit;
