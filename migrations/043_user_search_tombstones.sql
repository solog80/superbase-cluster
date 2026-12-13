-- 043_user_search_tombstones.sql
-- Emit a tombstone row whenever a public.users row is deleted, so the Go
-- service (gofn) user-index poller can delete the matching doc from OpenSearch
-- `saltmedia-users` within ~20s. App self-deletes go straight to Supabase via
-- PostgREST and never touch gofn, so a DB-level hook is the only reliable way
-- to catch them. The 10-minute full reindex remains the reconciliation backstop.

create table if not exists public.user_search_tombstones (
  id         text primary key,
  deleted_at timestamptz not null default now()
);

create index if not exists user_search_tombstones_deleted_at_idx
  on public.user_search_tombstones (deleted_at);

create or replace function public.users_emit_tombstone() returns trigger
language plpgsql as $$
begin
  insert into public.user_search_tombstones (id, deleted_at)
  values (old.id, now())
  on conflict (id) do update set deleted_at = now();
  return old;
end;
$$;

drop trigger if exists users_emit_tombstone_trg on public.users;
create trigger users_emit_tombstone_trg
  after delete on public.users
  for each row execute function public.users_emit_tombstone();
