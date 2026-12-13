-- 028_story_downloads.sql
-- Durable server-side media fetcher jobs. Public links only; downloaded files
-- are copied to QNAP and registered as story media.

begin;

alter table public.story_media
  add column if not exists source_url text,
  add column if not exists source_provider text,
  add column if not exists download_error text;

alter table public.story_media drop constraint if exists story_media_status_check;
alter table public.story_media add constraint story_media_status_check
  check (status in ('uploading', 'downloading', 'processing', 'ready', 'failed'));

create table if not exists public.story_download_jobs (
  id          uuid primary key default gen_random_uuid(),
  story_id    uuid not null references public.stories(id) on delete cascade,
  reporter_id text not null,
  source_url  text not null,
  provider    text not null default 'direct'
              check (provider in ('direct', 'dropbox', 'google_drive', 'wetransfer')),
  status      text not null default 'queued'
              check (status in ('queued', 'downloading', 'ready', 'failed')),
  attempts    int not null default 0,
  error       text,
  media_id    uuid references public.story_media(id) on delete set null,
  created_at  timestamptz not null default now(),
  updated_at  timestamptz not null default now(),
  started_at  timestamptz,
  finished_at timestamptz
);

create index if not exists story_download_jobs_status_idx
  on public.story_download_jobs (status, created_at);
create index if not exists story_download_jobs_story_idx
  on public.story_download_jobs (story_id, created_at desc);

drop trigger if exists story_download_jobs_set_updated_at on public.story_download_jobs;
create trigger story_download_jobs_set_updated_at
  before update on public.story_download_jobs
  for each row execute function public.set_updated_at();

alter table public.story_download_jobs enable row level security;
drop policy if exists story_download_jobs_service_all on public.story_download_jobs;
create policy story_download_jobs_service_all on public.story_download_jobs
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.story_download_jobs to service_role;

notify pgrst, 'reload schema';
commit;
