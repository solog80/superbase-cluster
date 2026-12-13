-- 033_web_article_html.sql
begin;

alter table public.stories
  add column if not exists web_article_html text;

notify pgrst, 'reload schema';
commit;
