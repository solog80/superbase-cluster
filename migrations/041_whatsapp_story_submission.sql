-- 041_whatsapp_story_submission.sql
-- Guided WhatsApp story drafts, media ingestion jobs and dedupe.
begin;

alter table public.story_media
  add column if not exists whatsapp_message_id text;

create unique index if not exists story_media_whatsapp_message_idx
  on public.story_media (whatsapp_message_id)
  where whatsapp_message_id is not null;

create table if not exists public.whatsapp_story_sessions (
  reporter_id      text primary key,
  phone            text not null,
  chat_id          text,
  step             text not null default 'title'
                   check (step in ('title','platforms','script','article','media','confirm')),
  title            text,
  platforms        text[] not null default '{}',
  story_date       date not null default current_date,
  script_html      text,
  web_article_html text,
  story_id         uuid references public.stories(id) on delete cascade,
  media_count      int not null default 0,
  expires_at       timestamptz not null,
  created_at       timestamptz not null default now(),
  updated_at       timestamptz not null default now()
);

create index if not exists whatsapp_story_sessions_expiry_idx
  on public.whatsapp_story_sessions (expires_at);

drop trigger if exists whatsapp_story_sessions_set_updated_at on public.whatsapp_story_sessions;
create trigger whatsapp_story_sessions_set_updated_at
  before update on public.whatsapp_story_sessions
  for each row execute function public.set_updated_at();

create table if not exists public.whatsapp_story_media_jobs (
  id           uuid primary key default gen_random_uuid(),
  story_id     uuid not null references public.stories(id) on delete cascade,
  media_id     uuid references public.story_media(id) on delete cascade,
  chat_id      text,
  message_id   text not null,
  mimetype     text,
  filename     text,
  size_bytes   bigint,
  status       text not null default 'queued'
               check (status in ('queued','downloading','storing','ready','failed')),
  attempts     int not null default 0,
  last_error   text,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now(),
  finished_at  timestamptz
);

create unique index if not exists whatsapp_story_media_jobs_message_idx
  on public.whatsapp_story_media_jobs (message_id);
create index if not exists whatsapp_story_media_jobs_pending_idx
  on public.whatsapp_story_media_jobs (status, created_at)
  where status in ('queued','downloading','storing');

drop trigger if exists whatsapp_story_media_jobs_set_updated_at on public.whatsapp_story_media_jobs;
create trigger whatsapp_story_media_jobs_set_updated_at
  before update on public.whatsapp_story_media_jobs
  for each row execute function public.set_updated_at();

alter table public.whatsapp_story_sessions enable row level security;
drop policy if exists whatsapp_story_sessions_service_all on public.whatsapp_story_sessions;
create policy whatsapp_story_sessions_service_all on public.whatsapp_story_sessions
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_story_sessions to service_role;

alter table public.whatsapp_story_media_jobs enable row level security;
drop policy if exists whatsapp_story_media_jobs_service_all on public.whatsapp_story_media_jobs;
create policy whatsapp_story_media_jobs_service_all on public.whatsapp_story_media_jobs
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_story_media_jobs to service_role;

notify pgrst, 'reload schema';
commit;
