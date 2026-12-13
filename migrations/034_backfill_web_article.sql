-- 034_backfill_web_article.sql
begin;

-- Legacy website stories kept their body in script_html. Move it into the new
-- website article field so strict submit validation works for existing rows.
update public.stories s
   set web_article_html = script_html
 where (s.web_article_html is null or btrim(s.web_article_html) = '')
   and s.script_html is not null
   and btrim(s.script_html) <> ''
   and exists (
     select 1 from public.story_filings f
      where f.story_id = s.id and f.platform = 'website'
   );

notify pgrst, 'reload schema';
commit;
