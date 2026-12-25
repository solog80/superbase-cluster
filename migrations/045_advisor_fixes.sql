-- 045_advisor_fixes.sql
-- Clear the safe Supabase Advisor warnings on the self-hosted cluster:
--   * function_search_path_mutable (9): pin search_path on public functions
--   * extension_in_public (1): move pg_trgm to the `extensions` schema
--   * duplicate_index (1): drop the duplicate pitches status index
--   * multiple_permissive_policies (1): drop redundant users_read (users_write ALL covers SELECT)
--   * unindexed_foreign_keys (13): add covering indexes for FK columns
--
-- Left intentionally (require an app-auth change, not a DB-only fix):
--   * rls_policy_always_true on users/users_write + chat insert policies
--   * rls_enabled_no_policy on user_search_tombstones (deny-all by design)
--   * unused_index (INFO; may be used by future queries)

-- 1) Pin search_path on flagged functions.
alter function public.ad_settings_touch_updated_at() set search_path = public, pg_temp;
alter function public.audit_events_append_only() set search_path = public, pg_temp;
alter function public.broadcast_config_touch_updated_at() set search_path = public, pg_temp;
alter function public.check_rate_limit(text, integer, integer) set search_path = public, pg_temp;
alter function public.enforce_daily_audit_lock() set search_path = public, pg_temp;
alter function public.get_hero_banners() set search_path = public, pg_temp;
alter function public.prevent_locked_filing_delete() set search_path = public, pg_temp;
alter function public.radio_avatars_touch_updated_at() set search_path = public, pg_temp;
alter function public.set_updated_at() set search_path = public, pg_temp;

-- 2) Move pg_trgm out of the exposed public schema; keep search_catalog working.
alter extension pg_trgm set schema extensions;
alter function public.search_catalog(text, text, integer, integer)
  set search_path = public, extensions, pg_temp;

-- 3) Drop the duplicate index (pitches_status_idx is identical and kept).
drop index if exists public.pitches_status_due_idx;

-- 4) Drop the redundant permissive SELECT policy (users_write ALL already grants
--    anon SELECT, so behavior is unchanged; removes the overlap warning).
drop policy if exists users_read on public.users;

-- 5) Covering indexes for unindexed foreign keys.
create index if not exists appeals_story_id_idx on public.appeals (story_id);
create index if not exists payout_statements_plan_id_idx on public.payout_statements (plan_id);
create index if not exists pitches_story_id_idx on public.pitches (story_id);
create index if not exists reporter_compensation_plan_id_idx on public.reporter_compensation (plan_id);
create index if not exists reporter_invitations_plan_id_idx on public.reporter_invitations (plan_id);
create index if not exists reporters_plan_id_idx on public.reporters (plan_id);
create index if not exists story_download_jobs_media_id_idx on public.story_download_jobs (media_id);
create index if not exists whatsapp_pitch_review_sessions_pitch_id_idx on public.whatsapp_pitch_review_sessions (pitch_id);
create index if not exists whatsapp_story_media_jobs_media_id_idx on public.whatsapp_story_media_jobs (media_id);
create index if not exists whatsapp_story_media_jobs_story_id_idx on public.whatsapp_story_media_jobs (story_id);
create index if not exists whatsapp_story_review_sessions_story_id_idx on public.whatsapp_story_review_sessions (story_id);
create index if not exists whatsapp_story_sessions_pitch_id_idx on public.whatsapp_story_sessions (pitch_id);
create index if not exists whatsapp_story_sessions_story_id_idx on public.whatsapp_story_sessions (story_id);
