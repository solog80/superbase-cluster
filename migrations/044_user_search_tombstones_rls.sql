-- 044_user_search_tombstones_rls.sql
-- Security hardening for the user-search tombstone table (043).
--
-- 1) Enable RLS with no policies: only roles that bypass RLS (service_role,
--    used by the gofn poller) can read/write the table via PostgREST.
-- 2) Revoke the default blanket grants from client roles (anon/authenticated).
-- 3) Make the trigger function SECURITY DEFINER so its INSERT still succeeds
--    when the deleting role is anon/authenticated (app self-deletes) even
--    though that role has no access to the tombstone table.

alter table public.user_search_tombstones enable row level security;

revoke all on public.user_search_tombstones from anon, authenticated;

alter function public.users_emit_tombstone() security definer;
alter function public.users_emit_tombstone() set search_path = public, pg_temp;
