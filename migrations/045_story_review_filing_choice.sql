-- 045_story_review_filing_choice.sql
-- Choose one or more filings for multi-platform story reviews on WhatsApp.
begin;
alter table public.whatsapp_story_review_sessions
  add column if not exists action text not null default 'reject',
  add column if not exists step text not null default 'reason',
  add column if not exists filing_ids text[] not null default '{}',
  add column if not exists reason text;
notify pgrst, 'reload schema';
commit;
