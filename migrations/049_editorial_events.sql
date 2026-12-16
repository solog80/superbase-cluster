-- Non-sensitive Realtime pulse table for editorial pitch/story changes.
-- Keeps pitches, stories, and story_filings strictly service_role-only while
-- letting open admin/editor browser tabs invalidate caches in real time.
CREATE TABLE IF NOT EXISTS public.editorial_events (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind text NOT NULL CHECK (kind IN ('pitch', 'story')),
  entity_id text NOT NULL,
  action text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS editorial_events_created_at_idx
  ON public.editorial_events (created_at DESC);

ALTER TABLE public.editorial_events ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS editorial_events_public_read ON public.editorial_events;
CREATE POLICY editorial_events_public_read
  ON public.editorial_events FOR SELECT
  TO public
  USING (true);

DROP POLICY IF EXISTS editorial_events_service_all ON public.editorial_events;
CREATE POLICY editorial_events_service_all
  ON public.editorial_events FOR ALL
  TO service_role
  USING (true)
  WITH CHECK (true);

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_publication_tables
    WHERE pubname = 'supabase_realtime' AND schemaname = 'public' AND tablename = 'editorial_events'
  ) THEN
    ALTER PUBLICATION supabase_realtime ADD TABLE public.editorial_events;
  END IF;
END $$;
