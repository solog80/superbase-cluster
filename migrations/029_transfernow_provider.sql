-- 029_transfernow_provider.sql
begin;

alter table public.story_download_jobs drop constraint if exists story_download_jobs_provider_check;
alter table public.story_download_jobs add constraint story_download_jobs_provider_check
  check (provider in ('direct', 'dropbox', 'google_drive', 'wetransfer', 'transfernow'));

notify pgrst, 'reload schema';
commit;
