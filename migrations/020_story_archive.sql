-- 020_story_archive.sql
-- Digital-library archive metadata for the reporter story portal.
-- Applied after 019_story_audit.sql on the Supabase primary (us1).

begin;

alter table public.stories add column if not exists slug text;
alter table public.stories add column if not exists archive_path text;
alter table public.stories add column if not exists archived_at timestamptz;

alter table public.story_media add column if not exists original_filename text;
alter table public.story_media add column if not exists original_storage_key text;
alter table public.story_media add column if not exists archive_key text;
alter table public.story_media add column if not exists archived_at timestamptz;

create index if not exists stories_archived_idx
  on public.stories (archived_at desc)
  where archived_at is not null;
create index if not exists stories_slug_idx on public.stories (slug);
create index if not exists story_media_archive_idx
  on public.story_media (archived_at)
  where archived_at is not null;

notify pgrst, 'reload schema';
commit;
