-- 023_review_fairness_pitches.sql
-- Review fairness (partial acceptance, second review, appeals, no-penalty
-- "not aired"), story-level quota credit, and editor pitches/assignments.
-- Applied after 022_filing_platforms.sql on the Supabase primary (us1).

begin;

-- ── Filing outcomes ─────────────────────────────────────────────────
alter table public.story_filings drop constraint if exists story_filings_status_check;
alter table public.story_filings add constraint story_filings_status_check
  check (status in ('pending', 'verified', 'rejected', 'changes_requested', 'not_aired', 'disputed'));

alter table public.story_filings
  add column if not exists review_reason_code text,
  add column if not exists rejection_state text not null default 'none'
    check (rejection_state in ('none', 'provisional', 'confirmed', 'overturned')),
  add column if not exists second_reviewer_id text,
  add column if not exists second_reviewed_at timestamptz,
  add column if not exists review_escalated_at timestamptz;

-- Pitches are audited too.
alter table public.audit_events drop constraint if exists audit_events_entity_type_check;
alter table public.audit_events add constraint audit_events_entity_type_check
  check (entity_type in ('story', 'filing', 'audit', 'statement', 'reporter', 'pitch'));

alter table public.stories drop constraint if exists stories_status_check;
alter table public.stories add constraint stories_status_check
  check (status in ('draft', 'submitted', 'changes_requested', 'verified',
                    'partially_verified', 'rejected', 'not_aired', 'withdrawn'));

-- ── Immutable review history ────────────────────────────────────────
create table if not exists public.filing_reviews (
  id          bigint generated always as identity primary key,
  filing_id   uuid not null,
  story_id    uuid not null,
  platform    text not null,
  action      text not null,
  status      text,
  reason_code text,
  note        text,
  actor_id    text,
  created_at  timestamptz not null default now()
);
create index if not exists filing_reviews_filing_idx
  on public.filing_reviews (filing_id, created_at desc);

-- ── Appeals ─────────────────────────────────────────────────────────
create table if not exists public.appeals (
  id              uuid primary key default gen_random_uuid(),
  filing_id       uuid not null references public.story_filings(id) on delete cascade,
  story_id        uuid not null references public.stories(id) on delete cascade,
  reporter_id     text not null,
  reason          text not null default '',
  status          text not null default 'open'
                  check (status in ('open', 'upheld', 'overturned', 'withdrawn')),
  requested_at    timestamptz not null default now(),
  resolved_by     text,
  resolved_at     timestamptz,
  resolution_note text
);
create unique index if not exists appeals_one_open_per_filing
  on public.appeals (filing_id) where status = 'open';
create index if not exists appeals_status_idx
  on public.appeals (status, requested_at);

-- ── Pitches / assignments ───────────────────────────────────────────
create table if not exists public.pitches (
  id             uuid primary key default gen_random_uuid(),
  title          text not null,
  summary        text,
  brief          text,
  platforms      text[] not null default '{}',
  reporter_id    text references public.reporters(id) on delete set null,
  created_by     text,
  status         text not null default 'open'
                 check (status in ('open', 'assigned', 'accepted', 'declined', 'converted', 'cancelled')),
  priority       text not null default 'normal'
                 check (priority in ('low', 'normal', 'high', 'urgent')),
  due_date       date,
  decline_reason text,
  story_id       uuid references public.stories(id) on delete set null,
  created_at     timestamptz not null default now(),
  updated_at     timestamptz not null default now()
);
create index if not exists pitches_reporter_idx
  on public.pitches (reporter_id, status, due_date);
create index if not exists pitches_status_idx
  on public.pitches (status, due_date);

drop trigger if exists pitches_set_updated_at on public.pitches;
create trigger pitches_set_updated_at
  before update on public.pitches
  for each row execute function public.set_updated_at();

-- ── RLS for the new tables ──────────────────────────────────────────
alter table public.filing_reviews enable row level security;
drop policy if exists filing_reviews_service_all on public.filing_reviews;
create policy filing_reviews_service_all on public.filing_reviews
  for all to service_role using (true) with check (true);

alter table public.appeals enable row level security;
drop policy if exists appeals_service_all on public.appeals;
create policy appeals_service_all on public.appeals
  for all to service_role using (true) with check (true);

alter table public.pitches enable row level security;
drop policy if exists pitches_service_all on public.pitches;
create policy pitches_service_all on public.pitches
  for all to service_role using (true) with check (true);

grant select, insert, update, delete
  on public.filing_reviews, public.appeals, public.pitches to service_role;
grant usage, select on sequence public.filing_reviews_id_seq to service_role;

-- ── Recommended weighting policy defaults ──────────────────────────
-- TV 1.0, Radio 0.75, Website 0.5, Social 0.25. The admin can adjust per reporter.
update public.reporters
   set default_tv_weight = 1.0,
       default_radio_weight = 0.75,
       default_website_weight = 0.5,
       default_social_weight = 0.25;

-- The threshold should use story-level weighted credit, not raw counts.
update public.compensation_plans
   set quota_basis = 'weight'
 where quota_basis = 'count';

-- ── Close a day: partial acceptance + second-review gate ───────────
create or replace function public.close_daily_audit(
  p_reporter text,
  p_date date,
  p_actor text,
  p_notes text default ''
) returns jsonb
language plpgsql
security definer
set search_path = public
as $$
declare
  v_audit public.daily_audits;
  v_total int;
  v_blocking int;
  v_verified_count int;
  v_verified_weight numeric(8,2);
  v_story record;
begin
  -- At cut-off, unresolved changes_requested become not_aired (no penalty,
  -- no quota/pay) so one platform cannot block the other verified platforms.
  insert into public.filing_reviews
    (filing_id, story_id, platform, action, status, reason_code, note, actor_id)
  select f.id, f.story_id, f.platform, 'not_aired', 'not_aired', 'not_resubmitted',
         'auto-converted at daily close', p_actor
    from public.story_filings f
    join public.stories s on s.id = f.story_id
   where s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn')
     and f.status = 'changes_requested';

  update public.story_filings f
     set status = 'not_aired',
         review_reason_code = coalesce(f.review_reason_code, 'not_resubmitted'),
         updated_at = now()
    from public.stories s
   where f.story_id = s.id
     and s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn')
     and f.status = 'changes_requested';

  select count(*) into v_total
    from public.story_filings f
    join public.stories s on s.id = f.story_id
   where s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn');

  if v_total = 0 then
    raise exception 'cannot close: no story filings for % on %', p_reporter, p_date;
  end if;

  -- A rejection must have been confirmed by the second reviewer before close.
  select count(*) into v_blocking
    from public.story_filings f
    join public.stories s on s.id = f.story_id
   where s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn')
     and (
       f.status = 'pending'
       or (f.status = 'rejected' and f.rejection_state = 'provisional')
     );

  if v_blocking > 0 then
    raise exception 'cannot close: % filing(s) still pending or awaiting second review', v_blocking;
  end if;

  -- Story-level quota credit:
  --   max intended platform weight + 0.25 per additional verified filing,
  --   capped at 1.25. TV not airing does not erase the story's effort.
  select count(*) filter (where f.status = 'verified')
    into v_verified_count
    from public.story_filings f
    join public.stories s on s.id = f.story_id
   where s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn');

  select coalesce(sum(credit), 0)
    into v_verified_weight
    from (
      select s.id,
             least(
               coalesce(max(f.weight), 0)
                 + 0.25 * greatest(count(*) filter (where f.status = 'verified') - 1, 0),
               1.25
             ) as credit
        from public.stories s
        join public.story_filings f on f.story_id = s.id
       where s.reporter_id = p_reporter
         and s.story_date = p_date
         and s.status not in ('draft', 'withdrawn')
       group by s.id
      having count(*) filter (where f.status = 'verified') > 0
    ) q;

  insert into public.daily_audits
    (id, reporter_id, audit_date, status, verified_count, verified_weight, closed_by, closed_at, notes)
  values
    (gen_random_uuid(), p_reporter, p_date, 'closed', v_verified_count, v_verified_weight, p_actor, now(), coalesce(p_notes, ''))
  on conflict (reporter_id, audit_date) do update
    set status = 'closed',
        verified_count = excluded.verified_count,
        verified_weight = excluded.verified_weight,
        closed_by = excluded.closed_by,
        closed_at = excluded.closed_at,
        notes = excluded.notes,
        updated_at = now()
  returning * into v_audit;

  update public.story_filings f
     set daily_audit_id = v_audit.id,
         updated_at = now()
    from public.stories s
   where f.story_id = s.id
     and s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn')
     and f.status = 'verified';

  -- Terminal story status. A story verified on at least one platform but not
  -- all is partially_verified; a story with only not_aired is not_aired.
  for v_story in
    select s.id,
           count(*) as total,
           count(*) filter (where f.status = 'verified') as verified,
           count(*) filter (where f.status in ('rejected', 'disputed')) as rejected
      from public.stories s
      join public.story_filings f on f.story_id = s.id
     where s.reporter_id = p_reporter
       and s.story_date = p_date
       and s.status not in ('draft', 'withdrawn')
     group by s.id
  loop
    update public.stories
       set status = case
         when v_story.verified = v_story.total then 'verified'
         when v_story.verified > 0 then 'partially_verified'
         when v_story.rejected > 0 then 'rejected'
         else 'not_aired'
       end,
       updated_at = now()
     where id = v_story.id;
  end loop;

  insert into public.audit_events
    (entity_type, entity_id, action, actor_id, from_status, to_status, note, metadata)
  values
    ('audit', v_audit.id::text, 'closed', p_actor, 'open', 'closed', coalesce(p_notes, ''),
     jsonb_build_object(
       'reporter_id', p_reporter,
       'audit_date', p_date,
       'verified_count', v_verified_count,
       'verified_weight', v_verified_weight
     ));

  return to_jsonb(v_audit);
end $$;

grant execute on function public.close_daily_audit(text, date, text, text) to service_role;

notify pgrst, 'reload schema';
commit;
