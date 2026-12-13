-- 031_story_upload_failures.sql
begin;

alter table public.story_media
  add column if not exists upload_error text;

create index if not exists story_media_uploading_idx
  on public.story_media (status, updated_at)
  where status = 'uploading';

notify pgrst, 'reload schema';
commit;
