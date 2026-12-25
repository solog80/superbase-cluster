-- Allow WhatsApp-only invites when the person has no email yet. The Google
-- email is captured when they accept the invite.
begin;

alter table public.reporter_invitations
  alter column email drop not null;

notify pgrst, 'reload schema';

commit;
