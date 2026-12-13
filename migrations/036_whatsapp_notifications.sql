-- 036_whatsapp_notifications.sql
-- Admin-managed WhatsApp alerts for Story Desk and a durable outbound queue.
-- OpenWA is the transport; email/FCM remain the fallback. Run on the primary.

begin;

alter table public.users
  add column if not exists phone text,
  add column if not exists whatsapp_alerts boolean not null default false,
  add column if not exists whatsapp_opted_out_at timestamptz;

alter table public.reporters
  add column if not exists whatsapp_alerts boolean not null default false,
  add column if not exists whatsapp_opted_out_at timestamptz;

alter table public.reporter_invitations
  add column if not exists whatsapp_alerts boolean not null default false;

create table if not exists public.whatsapp_outbox (
  id                  uuid primary key default gen_random_uuid(),
  recipient_kind      text not null check (recipient_kind in ('reporter', 'staff', 'invite')),
  recipient_id        text,
  to_phone            text not null,
  template_key        text not null,
  payload             jsonb not null default '{}'::jsonb,
  body                text not null,
  status              text not null default 'pending'
                      check (status in ('pending', 'sending', 'sent', 'delivered', 'read', 'failed', 'cancelled')),
  attempts            int not null default 0 check (attempts >= 0),
  next_attempt_at     timestamptz not null default now(),
  provider_message_id text,
  dedupe_key          text not null,
  last_error          text,
  created_at          timestamptz not null default now(),
  updated_at          timestamptz not null default now(),
  sent_at             timestamptz,
  delivered_at        timestamptz,
  read_at             timestamptz
);

create unique index if not exists whatsapp_outbox_dedupe_key_idx
  on public.whatsapp_outbox (dedupe_key);
create index if not exists whatsapp_outbox_pending_idx
  on public.whatsapp_outbox (status, next_attempt_at)
  where status = 'pending';
create index if not exists whatsapp_outbox_provider_idx
  on public.whatsapp_outbox (provider_message_id)
  where provider_message_id is not null;
create index if not exists whatsapp_outbox_recipient_idx
  on public.whatsapp_outbox (recipient_kind, recipient_id, created_at desc);

drop trigger if exists whatsapp_outbox_set_updated_at on public.whatsapp_outbox;
create trigger whatsapp_outbox_set_updated_at
  before update on public.whatsapp_outbox
  for each row execute function public.set_updated_at();

alter table public.whatsapp_outbox enable row level security;
drop policy if exists whatsapp_outbox_service_all on public.whatsapp_outbox;
create policy whatsapp_outbox_service_all on public.whatsapp_outbox
  for all to service_role using (true) with check (true);
grant select, insert, update, delete on public.whatsapp_outbox to service_role;

notify pgrst, 'reload schema';
commit;
