-- 042_story_source.sql
begin;
alter table public.stories add column if not exists source text not null default 'app';
notify pgrst, 'reload schema';
commit;
