# WhatsApp Story Submission — Implementation Plan

**Status:** IMPLEMENTED (v1)
**Repo / runtime:** `superbase-cluster/gofn` + `saltmedia-admin-app`
**Transport:** self-hosted OpenWA (`openwa-api` on Edge)

## Locked decisions

- Draft-first flow; reporter replies `SEND` to submit or `SAVE` to keep a draft.
- WhatsApp-compressed video is accepted on all platforms.
- Script and Website article are separate steps.
- Media types: images, video and audio.
- Social accepts an image **or** video. TV/Live TV still require video.
- Radio/Live Radio accept audio or video.
- Website stories require the Website article.
- TV/Radio/Social stories require the script.
- Story date defaults to today; `DATE YYYY-MM-DD` overrides it.
- Multiple media files per story.
- Only the first bot message starts with “Salt Media News Desk”; follow-ups omit it.
- Reporters start with `@story` or the “File story on WhatsApp” button.
- Editors/admins may use the same flow only if their reporter profile is active.

## Reporter flow

```text
@story
→ 1/N What is the story title?
→ platforms
→ script (if TV/Radio/Social)
→ website article (if Website)
→ send media files
→ DONE
→ SEND or SAVE
```

Commands: `CANCEL`, `DONE`, `SEND`, `SAVE`, `DATE YYYY-MM-DD`.

A draft story is created once title/platforms are known. Media is attached as it arrives.

## Data model

### `whatsapp_story_sessions`

- `reporter_id` primary key
- `phone`, `chat_id`
- `step` (`title`, `platforms`, `script`, `article`, `media`, `confirm`)
- `title`, `platforms text[]`, `story_date date`
- `script_html`, `web_article_html`
- `story_id uuid`
- `media_count int`
- `expires_at`, `created_at`, `updated_at`

### `whatsapp_story_media_jobs`

- `id uuid`
- `story_id uuid`, `media_id uuid`
- `chat_id`, `message_id`
- `mimetype`, `filename`, `size_bytes`
- `status` (`queued`, `downloading`, `storing`, `ready`, `failed`)
- `attempts`, `last_error`
- timestamps

### `story_media`

- add `whatsapp_message_id text`
- unique partial index where `whatsapp_message_id is not null`
- prevents duplicate media on webhook retries

## Media ingestion

1. `message.received` includes `media{mimetype,filename?,data?,omitted?,sizeBytes?}`.
2. Claim/dedupe the WhatsApp message id.
3. Insert a media job and a `story_media` row with status `downloading`.
4. Worker fetches:
   `GET /api/sessions/{sessionId}/messages/{chatId}/{messageId}/media`
5. Stream to a temp file; validate:
   - MIME in `storyKindForMime` (jpg/png/webp, mp4/mov/webm/m4v, mp3/wav/m4a/aac/ogg)
   - size <= `WHATSAPP_STORY_MAX_MEDIA_BYTES` (default 50 MB, OpenWA cap)
   - MP4/MOV has a `moov` atom
6. Store via the existing `storeStoryObject` path (QNAP/MinIO; Supabase fallback).
7. Mark `story_media.ready` and post a confirmation.
8. On failure, mark the media/job failed and keep the story draft.

Synchronous inline media under the webhook limit may skip the download step, but still go through validation/storage.

## Validation changes

`handleSubmitStory` currently requires video for TV/Social. Change:

- TV/Live TV: video
- Radio/Live Radio: audio or video
- Social: image or video
- Website: Website article; media optional
- Script required for TV/Radio/Social
- Website article required for Website

The app uploader must accept images:

- `StoryForm.tsx` ACCEPT adds `image/jpeg,image/png,image/webp`
- image preview (`<img>`) in the media list

## API/client additions

- `openWAClient.downloadMedia(ctx, chatID, messageID)` returns a stream or temp-file result.
- Story draft helper extracted from `handleCreateStory` so WhatsApp can create the same rows.
- Story submit helper extracted/reused from `handleSubmitStory`.
- WhatsApp flow: `whatsapp_story.go`, `whatsapp_story_media.go`.
- Webhook routing order:
  1. STOP
  2. pending pitch review reason
  3. pitch review
  4. story media
  5. story guided flow / pitch flow

## Frontend

- Stories page: **File story on WhatsApp** (`wa.me/256772846163?text=@story`) for reporters.
- Image support in the uploader and preview.
- WhatsApp source badge on story cards/detail.
- Media status/error messages for WhatsApp-created stories.

## Reliability / operations

- Queue media jobs; do not hold the webhook open for large videos.
- Temp files under `/var/lib/salt-gofn/whatsapp-story/`.
- Clean temp files on success/failure/cancel.
- Pause `SEND` while media jobs are still processing.
- Watch OpenWA send pacing; one story flow sends several prompts.
- No virus scan; MIME + size + MP4 validation only.

## Test checklist

- [x] Image tested end-to-end (OpenWA → QNAP)
- [ ] Video + audio end-to-end
- [ ] Website-only article
- [ ] TV with video
- [ ] Radio with audio
- [ ] Social with image only
- [x] Multiple media files supported (single file tested)
- [x] Duplicate webhook retry deduped
- [ ] Corrupted MP4
- [ ] Oversized file
- [x] `DONE`, `SAVE`, `CANCEL` tested
- [ ] `SEND` and `DATE` tested
- [x] QNAP object + `story_media` rows tested
- [x] Submit validation updated; automated endpoint test pending
- [ ] Story Desk review queue

## Implementation order

1. Migration: story sessions, media jobs, `story_media.whatsapp_message_id`.
2. Extract draft creation and submit helpers.
3. OpenWA media download + worker.
4. Guided WhatsApp story flow.
5. Social/image validation + frontend image support.
6. WhatsApp button/source badge.
7. End-to-end test and deploy.


## Current deployment

- Go: `salt-gofn:whatsapp-stories-20261213070202`
- Dashboard: `saltmedia-admin-rnmxrt1yq-solos-projects-b1066b33`
- Migrations: `041`, `042`
- Media worker starts with the mesh; OpenWA media is stored on QNAP.
- Tested: guided text flow, draft save, image download/storage, media cancel cleanup.
