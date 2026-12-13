-- 037_whatsapp_pitch_source.sql
-- Track pitches created from WhatsApp and deduplicate webhook retries.
begin;

alter table public.pitches
  add column if not exists source text not null default 'app',
  add column if not exists source_message_id text;

create unique index if not exists pitches_source_message_id_idx
  on public.pitches (source_message_id)
  where source_message_id is not null;

notify pgrst, 'reload schema';
commit;
