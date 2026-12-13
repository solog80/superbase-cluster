-- 024_pitch_workflow.sql
-- Reporter-created pitches with editor approval.
-- Applied after 023_review_fairness_pitches.sql on the Supabase primary (us1).

begin;

alter table public.pitches drop constraint if exists pitches_status_check;
alter table public.pitches add constraint pitches_status_check
  check (status in (
    'pending', 'approved', 'rejected', 'changes_requested',
    'converted', 'cancelled',
    -- legacy values kept for older rows:
    'open', 'assigned', 'accepted', 'declined'
  ));

alter table public.pitches alter column status set default 'pending';

alter table public.pitches
  add column if not exists reviewed_by text,
  add column if not exists reviewed_at timestamptz,
  add column if not exists review_note text,
  add column if not exists submitted_at timestamptz not null default now();

create index if not exists pitches_status_due_idx
  on public.pitches (status, due_date);

notify pgrst, 'reload schema';
commit;
