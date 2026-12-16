-- Allow Smash (fromsmash.com) as a story download job provider.
ALTER TABLE public.story_download_jobs
  DROP CONSTRAINT IF EXISTS story_download_jobs_provider_check;

ALTER TABLE public.story_download_jobs
  ADD CONSTRAINT story_download_jobs_provider_check
  CHECK (provider IN ('direct', 'dropbox', 'google_drive', 'wetransfer', 'transfernow', 'fromsmash'))
  NOT VALID;

ALTER TABLE public.story_download_jobs
  VALIDATE CONSTRAINT story_download_jobs_provider_check;
