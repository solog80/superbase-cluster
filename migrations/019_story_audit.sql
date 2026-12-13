-- 019_story_audit.sql
-- Editorial story desk: filing review + atomic daily audit close/reopen.
-- Applied after 018_reporter_stories.sql on the Supabase primary (us1).
--
-- The close/reopen functions run as SECURITY DEFINER so they can set the
-- transaction-local app.allow_audit_unlock GUC that the daily-lock trigger
-- checks. They are callable only with the service-role key.

begin;

-- Allow the derived terminal story states used by the daily audit.
do $$
begin
  alter table public.stories drop constraint if exists stories_status_check;
  alter table public.stories add constraint stories_status_check
    check (status in ('draft', 'submitted', 'changes_requested', 'verified', 'rejected', 'withdrawn'));
exception when duplicate_object then
  null;
end $$;

create index if not exists stories_status_date_idx
  on public.stories (status, story_date desc);
create index if not exists stories_reporter_status_idx
  on public.stories (reporter_id, story_date, status);

-- ─────────────────────── Close a reporter's day ─────────────────────
-- Rules:
--   * the reporter must have at least one filing for the day
--   * no filing may still be pending or changes_requested
--   * verified filings are attached to the closed audit and counted
--   * stories become 'verified' (all filings verified) or 'rejected'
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
  v_pending int;
  v_verified_count int;
  v_verified_weight numeric(8,2);
  v_story record;
begin
  select count(*),
         count(*) filter (where f.status in ('pending', 'changes_requested')),
         count(*) filter (where f.status = 'verified'),
         coalesce(sum(f.weight) filter (where f.status = 'verified'), 0)
    into v_total, v_pending, v_verified_count, v_verified_weight
    from public.story_filings f
    join public.stories s on s.id = f.story_id
   where s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn');

  if v_total = 0 then
    raise exception 'cannot close: no story filings for % on %', p_reporter, p_date;
  end if;
  if v_pending > 0 then
    raise exception 'cannot close: % filing(s) still pending or changes_requested', v_pending;
  end if;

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

  -- Attach the verified filings to this audit (payroll evidence).
  update public.story_filings f
     set daily_audit_id = v_audit.id,
         updated_at = now()
    from public.stories s
   where f.story_id = s.id
     and s.reporter_id = p_reporter
     and s.story_date = p_date
     and s.status not in ('draft', 'withdrawn')
     and f.status = 'verified';

  -- Terminal story status for the day.
  for v_story in
    select s.id,
           bool_and(f.status = 'verified') as all_verified
      from public.stories s
      join public.story_filings f on f.story_id = s.id
     where s.reporter_id = p_reporter
       and s.story_date = p_date
       and s.status not in ('draft', 'withdrawn')
     group by s.id
  loop
    update public.stories
       set status = case when v_story.all_verified then 'verified' else 'rejected' end,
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

-- ─────────────────────── Reopen a reporter's day ────────────────────
-- Admin-only at the API layer. Clears the audit attachment, reopens the audit,
-- and puts the day's stories back into review so a correction can be made.
create or replace function public.reopen_daily_audit(
  p_reporter text,
  p_date date,
  p_actor text,
  p_reason text
) returns jsonb
language plpgsql
security definer
set search_path = public
as $$
declare
  v_audit public.daily_audits;
begin
  perform set_config('app.allow_audit_unlock', 'on', true);

  select * into v_audit
    from public.daily_audits
   where reporter_id = p_reporter and audit_date = p_date
   for update;
  if not found then
    raise exception 'no audit found for % on %', p_reporter, p_date;
  end if;
  if v_audit.status <> 'closed' then
    raise exception 'audit is not closed';
  end if;

  update public.story_filings f
     set daily_audit_id = null,
         updated_at = now()
    from public.stories s
   where f.story_id = s.id
     and s.reporter_id = p_reporter
     and s.story_date = p_date
     and f.daily_audit_id = v_audit.id;

  update public.stories
     set status = 'submitted',
         updated_at = now()
   where reporter_id = p_reporter
     and story_date = p_date
     and status in ('verified', 'rejected');

  update public.daily_audits
     set status = 'open',
         closed_by = null,
         closed_at = null,
         updated_at = now()
   where id = v_audit.id
   returning * into v_audit;

  insert into public.audit_events
    (entity_type, entity_id, action, actor_id, from_status, to_status, note, metadata)
  values
    ('audit', v_audit.id::text, 'reopened', p_actor, 'closed', 'open', coalesce(p_reason, ''),
     jsonb_build_object('reporter_id', p_reporter, 'audit_date', p_date));

  return to_jsonb(v_audit);
end $$;

grant execute on function public.reopen_daily_audit(text, date, text, text) to service_role;

notify pgrst, 'reload schema';

commit;
