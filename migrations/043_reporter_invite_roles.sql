-- 043_reporter_invite_roles.sql
begin;
alter table public.reporter_invitations
  add column if not exists role text not null default 'reporter'
  check (role in ('reporter', 'editor'));
notify pgrst, 'reload schema';
commit;
