-- 027_joomla_author_mapping.sql
-- Map a Joomla author (the author selected on a web article) to a reporter
-- account so web publications credit the selected author, not the publisher.

begin;

alter table public.reporters
  add column if not exists joomla_author_id text,
  add column if not exists joomla_author_name text;

create unique index if not exists reporters_joomla_author_uk
  on public.reporters (joomla_author_id)
  where joomla_author_id is not null;

notify pgrst, 'reload schema';
commit;
