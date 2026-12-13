-- 025_active_reporters.sql
-- Distinguish active reporters from editor/admin author profiles.
-- Applied after 024_pitch_workflow.sql on the Supabase primary (us1).

begin;

alter table public.reporters
  add column if not exists is_reporter boolean not null default true;

-- Solomon Ato (admin; sample/test stories) and Kalema Robert (editor) are not
-- active reporters. Sentaum (editor) remains an active reporter.
update public.reporters
   set is_reporter = false
 where id in (
   'lb3k9EwAR0U8KbjbeyYnyolW4ZZ2', -- Solomon Ato (admin)
   'DhtKJqcPyDbz7XrfeSOLBYGc2u42'  -- Kalema Robert (editor)
 );

-- Remove the zero-value drafts created for those non-reporters.
delete from public.payout_statements
 where reporter_id in (
   'lb3k9EwAR0U8KbjbeyYnyolW4ZZ2',
   'DhtKJqcPyDbz7XrfeSOLBYGc2u42'
 )
   and status = 'draft'
   and verified_count = 0
   and coalesce(total_amount, 0) = 0;

create index if not exists reporters_active_idx
  on public.reporters (is_reporter, active);

notify pgrst, 'reload schema';
commit;
