-- Allow WhatsApp group targets in whatsapp_outbox and configure
-- platform-filtered group routing (starting with Live Radio).
ALTER TABLE public.whatsapp_outbox
  DROP CONSTRAINT IF EXISTS whatsapp_outbox_recipient_kind_check;

ALTER TABLE public.whatsapp_outbox
  ADD CONSTRAINT whatsapp_outbox_recipient_kind_check
  CHECK (recipient_kind IN ('reporter', 'staff', 'invite', 'group'))
  NOT VALID;

ALTER TABLE public.whatsapp_outbox
  VALIDATE CONSTRAINT whatsapp_outbox_recipient_kind_check;

CREATE TABLE IF NOT EXISTS public.whatsapp_group_routes (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  group_jid text NOT NULL UNIQUE,
  group_name text NOT NULL DEFAULT '',
  platforms text[] NOT NULL DEFAULT '{}',
  send_pitches boolean NOT NULL DEFAULT true,
  send_stories boolean NOT NULL DEFAULT true,
  replace_staff_dms boolean NOT NULL DEFAULT false,
  allow_group_review boolean NOT NULL DEFAULT true,
  enabled boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS whatsapp_group_routes_enabled_idx
  ON public.whatsapp_group_routes (enabled)
  WHERE enabled = true;

ALTER TABLE public.whatsapp_group_routes ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS whatsapp_group_routes_service_all ON public.whatsapp_group_routes;
CREATE POLICY whatsapp_group_routes_service_all
  ON public.whatsapp_group_routes FOR ALL
  TO service_role
  USING (true)
  WITH CHECK (true);

INSERT INTO public.whatsapp_group_routes (
  group_jid,
  group_name,
  platforms,
  send_pitches,
  send_stories,
  replace_staff_dms,
  allow_group_review,
  enabled
)
VALUES (
  '120363413615952129@g.us',
  'SALT FM LIVE NEWS BROADCAST',
  ARRAY['live_radio'],
  true,
  false,
  false,
  true,
  true
)
ON CONFLICT (group_jid) DO UPDATE
SET
  group_name = EXCLUDED.group_name,
  platforms = EXCLUDED.platforms,
  send_pitches = EXCLUDED.send_pitches,
  send_stories = EXCLUDED.send_stories,
  replace_staff_dms = EXCLUDED.replace_staff_dms,
  allow_group_review = EXCLUDED.allow_group_review,
  enabled = EXCLUDED.enabled,
  updated_at = now();
