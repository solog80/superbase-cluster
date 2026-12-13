-- 030_story_download_progress.sql
begin;

alter table public.story_download_jobs
  add column if not exists progress int not null default 0,
  add column if not exists bytes_downloaded bigint not null default 0,
  add column if not exists bytes_total bigint not null default 0;

alter table public.story_download_jobs drop constraint if exists story_download_jobs_progress_check;
alter table public.story_download_jobs add constraint story_download_jobs_progress_check
  check (progress between 0 and 100);

notify pgrst, 'reload schema';
commit;
