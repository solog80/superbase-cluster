-- 055_user_page_tags.sql
-- Per-user page-view tags, starting with the admin role.
-- Roles stay unchanged; admin users with tags other than 'all' only see the
-- pages listed in their tags.
begin;

alter table public.users
  add column if not exists tags text[] not null default '{}';

-- Existing admins keep full access. New/updated admins get their claim and
-- tags written by the gofn user-management handlers.
update public.users
  set tags = array['all']
  where role = 'admin'
    and (tags is null or cardinality(tags) = 0);

notify pgrst, 'reload schema';
commit;
