-- 032_story_joomla_links.sql
begin;

alter table public.stories
  add column if not exists joomla_article_id text,
  add column if not exists joomla_article_state int;

create unique index if not exists stories_joomla_article_uidx
  on public.stories (joomla_article_id)
  where joomla_article_id is not null;

notify pgrst, 'reload schema';
commit;
