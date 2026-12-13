# Reporter Story Portal — Plan

Internal editorial contribution ledger for Salt Media reporters. Reporters file
stories (script + mp4/mp3 media), editors verify each filing and lock a daily audit,
and the system tallies verified story weight per reporter per month against a
configurable base (default **60 stories**) for payroll.

Runs inside `saltmedia-admin-app` (Next.js), backed by the `superbase-cluster` mesh.
Writes go to the **us1 Supabase primary**; media lives on the **QNAP**; editorial
analytics run on **TimescaleDB** (QNAP).

> Status: **Phases 1–3 implemented and deployed.** Phase 1 = schema + roles; Phase 2 =
> story submission (script, TV/Radio filings, chunked mp4/mp3 upload, preview); Phase 3 =
> editorial story desk with per-filing review, atomic daily close/reopen, and a
> locked audit trail. Closing a day also archives it into the QNAP digital library
> (`library/<YYYY>/<MM>/<DD>/...`). Phase 4 adds monthly payout statements
> (TV 10,000 / Radio 5,000 UGX, plus configurable Website/Social rates and senior
> threshold plans). Live on us1/QNAP + the admin dashboard.

---

## 1. Locked decisions

| Decision | Choice |
|---|---|
| Story counting | **Configurable weight** per platform filing (`story_filings.weight`), defaults 1.0 |
| What counts toward pay | **Editor-verified filings only** (drafts/submitted/rejected never count) |
| Audit model | **Per-filing verify + daily lock** (immutable once the day is closed) |
| Airing verification | **Manual by editors** (no traffic-log auto-match) |
| Author access | **`reporter`, `editor`, and `admin`** can file their own stories; editors/admins can also review. Reporters are restricted to `/stories`. |
| Media | Plain **mp4/mp3/etc.** uploads; **no signed URLs / presigned / HMAC** |

---

## 2. Architecture

```
Reporter browser
   │  Firebase session cookie
   ▼
Next.js dashboard  ──/api/*──►  Go mesh /api/v1 (service key + verified actor)
   │                                   │
   │ media (TUS, plain)                ├─► PostgREST /rest/v1 ──► us1 PRIMARY (truth)
   ▼                                   └─► outbox ──► TimescaleDB (QNAP, analytics)
tusd ──► MinIO (QNAP)  ── preview via Go Range stream (session-authorized)
```

Principles:

- **Payroll truth stays on us1/Supabase.** Timescale/QNAP is analytics only and must
  never block submissions or payment.
- Dashboard never receives the service-role key; all privileged calls are server-side.
- Writes hit the primary. Payroll/audit reads are pinned to us1 (read-your-writes),
  not replicas/CDN.
- Media is stored on QNAP, not us1's 129 GB disk.
- No signing: access is controlled by the dashboard session + Go service routes.

---

## 3. Data model (Supabase `migrations/018_reporter_stories.sql`)

| Table | Purpose / key columns |
|---|---|
| `reporters` | `id` (Firebase uid / `users.id`), `full_name`, `employee_code`, `phone`, `active`, `default_tv_weight`, `default_radio_weight`, `start_date` |
| `compensation_plans` | `id`, `name`, `monthly_base_stories` (default 60), `base_amount`, `per_weight_rate`, `currency`, `effective_from/to` |
| `reporter_compensation` | `reporter_id`, `plan_id`, `effective_from` |
| `stories` | `id`, `reporter_id`, `title`, `summary`, `script_html`, `story_date`, `program`, `status` (`draft/submitted/changes_requested/verified/rejected/withdrawn`), `submitted_at` |
| `story_filings` | `id`, `story_id`, `platform` (`tv/radio/website/social`), `weight`, `status` (`pending/verified/rejected/changes_requested`), `reviewed_by/at`, `review_note`, `daily_audit_id`; unique `(story_id, platform)` |
| `story_media` | `id`, `story_id`, `kind` (`video/audio/image/document`), `provider`, `storage_key`, `playback_url`, `thumbnail_url`, `mime_type`, `size_bytes`, `duration_s`, `status` |
| `daily_audits` | `id`, `reporter_id`, `audit_date`, `status` (`open/closed`), `verified_count`, `verified_weight`, `closed_by/at`, `notes`; unique `(reporter_id, audit_date)` |
| `audit_events` | Append-only: `id`, `entity_type`, `entity_id`, `action`, `actor_id`, `from_status`, `to_status`, `note`, `metadata`, `created_at` |
| `payout_statements` | `id`, `reporter_id`, `period_start/end`, `plan_id`, `base_stories`, `verified_count`, `verified_weight`, amounts, `status` (`draft/stale/approved/paid`), `approved_by/at`; unique `(reporter_id, period_start)` |

`019_story_audit.sql` adds the terminal `verified`/`rejected` story states and the
atomic `close_daily_audit` / `reopen_daily_audit` SQL functions (SECURITY DEFINER,
service-role only). Close validates that no filing is still pending or
changes-requested, attaches verified filings to the audit, computes count/weight,
and sets each story terminal. Reopen clears the attachment under a transaction-local
lock bypass, reopens the day, and writes an audit event.

### Rules enforced in the DB

- `audit_events` is append-only (trigger rejects UPDATE/DELETE).
- A `story_filings` row attached to a **closed** `daily_audits` cannot change
  `status`, `weight`, or `daily_audit_id` unless an admin sets the session GUC
  `app.allow_audit_unlock = 'on'` (the reopen path) — and the reopen is logged.
- RLS is enabled on every table with **service_role only** policies. This is internal
  payroll data; there is no anon/public access.
- Indexes on `(reporter_id, story_date)`, filing status, `daily_audit_id`, and
  statement period.

### Counting

```
verified_weight = SUM(story_filings.weight)
  WHERE status = 'verified'
    AND story_date IN period
    AND daily_audit.status = 'closed'

verified_count = COUNT(verified story_filings)
```

Weight defaults come from the reporter's platform defaults. **Only editors/admins
may override a weight**, and every override is written to `audit_events`.

---

## 4. Workflow

```
draft ──submit──► submitted ──verify──► verified ──day close──► locked
                     │  ├──reject──► rejected
                     │  └──changes_requested──► submitted
                     └──withdraw──► withdrawn
```

- Authors (reporter/editor/admin) edit only while `draft` or `changes_requested`.
- An author profile is auto-created on first filing for any staff role; admins can edit names/weights on `/reporters`.
- Editor reviews **each filing**, so the TV version can pass while Radio needs changes.
- Reviewing your own story shows a separation-of-duties warning in the story desk.
- Review **Notes** are emailed to the reporter from `no-reply@saltmedia.ug`.
  Approvals also email even when no note was entered; delivery is asynchronous
  and never blocks the review. Auto-web approvals notify the credited reporter
  too.
- A story may target one or both platforms; each filing counts independently.
- **Draft recovery:** `/stories/new` lists the reporter's recent drafts so they
  can continue an existing draft instead of creating a duplicate.
- **Upload state:** a `story_media` row is created at upload init (`uploading`).
  Completing updates it to `ready`; missing chunks, a missing MP4 `moov` atom,
  or a store failure mark it `failed`; abandoned uploads are marked failed after
  10 minutes without a part. The story view shows the status and lets the owner
  remove the failed media.
- **Resume upload:** staging chunks are kept after a failed/incomplete upload.
  The owner can click **Resume upload**, select the same file, and only the
  missing chunks are sent before finalizing. If the staging session was removed,
  they must remove the failed media and upload again.
- **Content required before submission:** TV/Radio/Social stories need a
  non-empty Script (plus their media); Website stories need non-empty Articles
  (Website). Only tags/whitespace do not count. Saving a draft is still allowed.
- **Multiple media:** the story form accepts multiple video/audio files; they are
  uploaded sequentially and all attached to the story.
- **Website article field:** when Website is selected, the story form shows an
  **Articles (Website)** editor. Joomla drafts use `stories.web_article_html`;
  `script_html` remains for TV/Radio/Social. Legacy web stories fall back to
  `script_html` until the Articles field is filled.
- **Web approval / Joomla draft:** approving a website filing creates an
  **unpublished** Joomla article (`state=0`), stores its ID on
  `stories.joomla_article_id`, and credits the reporter's Joomla author alias.
  The category defaults to `JOOMLA_WEB_STORY_CATEGORY_ID` (default `13`, LOCAL).
  Publishing that article later matches the linked story, so the auto-web hook
  updates/verifies it instead of creating a duplicate Story Desk entry.
- **Delete story:** owners can permanently delete drafts, changes-requested
  stories and withdrawn stories. Statuses with approved filings or a closed audit
  are blocked. Media objects and staging chunks are deleted with the story; a
  linked unpublished Joomla draft is deleted too, while published web stories
  are protected. The deletion is recorded in `audit_events`.
- **Withdrawn stories:** withdrawing a submitted story does not lock it.
  The reporter can edit fields/media and **Resubmit for review**; submitting
  resets the filings to pending and returns the story to the review queue.
- **Counting:** an editor approves (`verified` status) a filing and it counts
  toward the day's audit and the month's payout immediately. The UI says
  **Approve/Approved**; the stored status remains `verified`.
- **Daily lock (archive):** closing a day is optional for pay. It snapshots the
  day, attaches `daily_audit_id` to approved filings, archives stories/media, and
  locks further review actions. Late auto-web stories still count in payouts
  without reopening, but are not part of the closed archive snapshot.
- Admin may reopen a locked day with a reason; the change is audited.

---

## 5. Backend API (Go mesh — `superbase-cluster/gofn`)

New files `stories.go`, `story_media.go`, `story_payouts.go`, wired into
`gofn/main.go`. All endpoints require the **service key** (same pattern as payments)
and are called only by the dashboard, which derives the actor from the session cookie.

| Endpoint | Caller | Purpose |
|---|---|---|
| `listReporters` / `createReporter` / `updateReporter` | admin | profiles, default weights, plan |
| `listStories` / `getStory` | reporter (own) / editor / admin | filtered lists |
| `createStory` / `updateStory` / `submitStory` / `withdrawStory` | reporter | owner + editable-status enforced server-side |
| `reviewFiling` | editor/admin | verify / reject / request changes; weight override audited |
| `getDailyAudit` / `closeDailyAudit` / `reopenDailyAudit` | editor/admin | daily lock |
| `getMonthlyStatement` / `listStatements` / `generateStatements` / `approveStatement` / `markPaid` | admin (reporter reads own) | payroll |
| `storyUploadInit` / `storyUploadPart` / `storyUploadComplete` | dashboard | chunked mp4/mp3 upload; registers `story_media` on completion |
| `getStoryMedia` / `deleteStoryMedia` | reporter/editor | Range stream or `?download=1` attachment from QNAP / remove draft media |
| `listLibrary` | editor/admin | archived stories with media, filters, and archive paths |
| `getStoryAnalytics` | admin/editor | read TSDB rollups |
| `listCompensationPlans` / `createCompensationPlan` / `updateCompensationPlan` | admin (read editor) | TV/Radio rates, threshold plans |
| `generateStatements` / `listStatements` | admin | compute/read monthly payouts |
| `approveStatement` / `markPaid` | admin | freeze/complete a statement |

Every state change writes an `audit_event` and enqueues a TSDB event.

---

## 6. Media storage (QNAP)

- **Upload:** the browser splits the file into 3 MiB chunks and posts each chunk
  through the dashboard (`/api/stories/upload/part`) → Go `storyUploadPart` →
  staged under `STORIES_UPLOAD_DIR`. On completion Go assembles the file and writes
  it to **MinIO `salt-stories` on QNAP**. If `STORIES_S3_*` is unset, it falls back
  to mesh Supabase Storage so the flow still works during provisioning.
- **No signing:** access is gated by the Firebase session + the dashboard's
  service-key server routes. No presigned URLs or HMAC tokens.
- **Playback/preview:** Go `getStoryMedia` streams the object from QNAP with HTTP
  Range support. mp4 video and mp3/wav/m4a audio play directly in the browser.
- **Downloads:** the same endpoint with `?download=1` sets `Content-Disposition:
  attachment` and streams the original file; the editor and author pages show a
  Download button next to each media file.
- **Scripts:** sanitized HTML in Supabase.
- MinIO stays tailnet-only; nothing is exposed publicly.

Env on us1:

```sh
STORIES_S3_ENDPOINT=http://100.116.185.70:9000
STORIES_S3_BUCKET=salt-stories
STORIES_S3_ACCESS_KEY=...
STORIES_S3_SECRET_KEY=...
STORIES_S3_REGION=us-east-1
STORIES_UPLOAD_DIR=/var/lib/salt-gofn/story-uploads
STORIES_MAX_BYTES=2147483648
```

---

## 7. Analytics (TimescaleDB — QNAP)

`migrations/tsdb_019_story_analytics.sql`:

- **`editorial_events`** hypertable: `event_id`, `occurred_at`, `story_id`,
  `filing_id`, `reporter_id`, `platform`, `event_type`, `actor_id`, `weight`,
  `story_date`, `review_latency_seconds`, `metadata`.
- **Continuous aggregates:** `reporter_daily_stats` (submissions, verified,
  rejected, weight) and `reporter_monthly_stats` (verified weight, count,
  rejection rate, avg review latency).
- **Ingestion:** new `outboxKindStoryEvent` in `gofn/outbox_jobs.go`; events are
  buffered on us1 when QNAP is down and replayed by the existing outbox drainer.
- **Non-authoritative:** analytics may be stale or down; payroll is computed from
  Supabase only.

---

## 8. Dashboard (`saltmedia-admin-app`)

| Route | Audience | Purpose |
|---|---|---|
| `/stories`, `/stories/new`, `/stories/[id]` | reporter/editor/admin | My Stories: list, script editor, mp4/mp3 upload, save/submit/withdraw |
| `/story-audit`, `/story-audit/[storyId]` | editor/admin | queue by reporter/day, preview, per-filing verify/reject/weight override, daily close/reopen |
| `/library` | editor/admin | Digital Library: browse archived stories by date/search, download original media |
| `/reporters` | admin | create staff logins, author profiles, default TV/Radio weights |
| `/payouts` | admin | monthly statements, plan editor, export (CSV/PDF), approve/paid |
| `/analytics/stories` | admin/editor | TSDB rollups |

Role plumbing:

- `middleware.ts` allows `reporter` only into `/stories` + `/api/stories`, and adds
  `/stories` + `/story-audit` for editors.
- `api/login` accepts `reporter`; the login page redirects reporters to `/stories`.
- `Sidebar` renders a minimal **My Stories** nav for reporters and **Story Desk**,
  **Reporters**, **Payouts** for editors/admins.
- `lib/session.ts` includes `reporter` in editorial staff roles.

---

## 9. Payroll / monthly statements

- A statement snapshots `verified_count`, `verified_weight`, and the plan applied.
- `base_stories` defaults to 60. Amounts are configurable per plan; if no amounts are
  configured the statement is **counts-only** for finance.
- `generateStatements` is idempotent. Reopening a locked day marks affected draft
  statements `stale` so they are regenerated before approval.
- Approval freezes the statement; `markPaid` records finance completion.
- Reporters can view their own monthly count/weight but cannot edit statements.

---

## 10. Security & correctness

- Story tables are service-role only; no anon/public exposure.
- Reporter isolation is enforced in the Go layer (`reporter_id` = actor from the
  verified dashboard session).
- Append-only audit log + daily-lock trigger (defense in depth).
- Weight overrides, unlocks, and statement changes are audited with actor + reason.
- Validate MIME/size on upload; optional antivirus scan later.
- After DDL, restart `supabase-rest` and each replica's PostgREST (schema cache).

---

## 11. Phased delivery

| Phase | Work | Done when |
|---|---|---|
| **1. Schema + roles** ✅ | Migration `018`, TSDB `019`, `reporter` role, middleware/sidebar/login, placeholder routes | Reporter logs in to `/stories` only; tables/RLS/triggers applied; replica REST restarted |
| **2. Submission** ✅ | Story CRUD, script editor, filings/weights, chunked QNAP upload, preview, Reporters admin | Reporter files TV + Radio story with mp4/mp3 and script |
| **3. Audit** ✅ | Story desk, verify/reject/changes, weight override, atomic daily close/reopen, trail UI | Editor verifies and locks a day; locked day cannot be edited (trigger + closed-audit guard) |
| **4. Payout** ✅ | Statements, TV/Radio rates, 60 base, senior fallback, CSV/PDF, approve/paid | Admin generates and approves a month matching verified weight |
| **5. Analytics** | Story events + continuous aggregates + dashboards | Analytics render; outbox survives QNAP outage |
| **6. Hardening** | Go tests, trigger/RLS tests, e2e, runbook | Tests green; runbook covers unlock, outage, month close |

---

## 12. Risks & gotchas

- **QNAP outage:** uploads pause and can be retried; analytics buffered by outbox;
  payroll unaffected.
- **Timescale down:** analytics dashboards degrade only.
- **Replica DDL:** restart `supabase-rest` + each replica's PostgREST after migrations.
- **Timezone/cut-off:** attribution uses `story_date` in Africa/Kampala with a
  configurable grace window.
- **Weight abuse:** reporters cannot set weight; editor overrides are audited.
- **Duplicates:** warn on same reporter/date/title; do not hard-block.
- **Large files:** enforce size/MIME caps; stream via tusd, never through Next.js.

---

## 13. Deployment runbook (applied)

```sh
# 1. Supabase primary (us1)
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/018_reporter_stories.sql
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/019_story_audit.sql
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/020_story_archive.sql
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/021_payouts.sql
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/022_filing_platforms.sql
docker exec -i supabase-db psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  < migrations/028_story_downloads.sql
docker restart supabase-rest
# replicas:
#   origin-contabo / origin2-salt2 / Edge2: docker restart supabase-rest-replica
#   nas-ts: <qnap-docker> restart supabase-rest-replica

# 2. TimescaleDB (QNAP)
<qnap-docker> exec -i timescale-db psql -U postgres -d analytics -v ON_ERROR_STOP=1 \
  < migrations/tsdb_019_story_analytics.sql

# 3. QNAP MinIO (story media)
#    bucket: salt-stories
#    dedicated user: salt-stories (rw on the bucket)
#    service env on us1: /opt/supabase-gofn/secrets/stories.env (chmod 600)

# 4. Go mesh service (us1)
cd gofn && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/salt-gofn .
scp /tmp/salt-gofn Edge:/opt/supabase-gofn/salt-gofn
ssh Edge 'cd /opt/supabase-gofn && docker build -t salt-gofn:reporter-stories-$(date +%Y%m%d%H%M%S) .'
# recreate supabase-api with the existing env + stories.env, same mounts/ports:
#   -p 8090:8090 -p 8092:8092/udp
#   -e ENV_FILE=/app/email.env   # required: loads SMTP_* / MOMO_* / YO_* from the mount
#   -v /opt/salt-secrets/email.env:/app/email.env:ro
#   -v /opt/supabase-gofn/spool:/var/lib/salt-gofn
#   --network supabase_default --restart unless-stopped

# 5. Dashboard (Vercel)
cd saltmedia-admin-app && vercel --prod
```

### Server-side media links (migration 028)

Drafts and changes-requested stories can attach media from a **public** link
instead of an upload. The dashboard queues a `story_download_jobs` row; the Go
worker downloads it (direct, Dropbox, Google Drive, WeTransfer best-effort,
TransferNow),
stores it on QNAP, and inserts a ready `story_media` row with `source_url` and
`source_provider`. The source link is shown on the story, review and library
screens and is included in the archive `metadata.json`.

- Public links only; private/mesh addresses are blocked at request, redirect and
  dial time (SSRF guard).
- Size cap: `STORIES_MAX_BYTES` (default 2 GB); MIME must be video/audio.
- WeTransfer automation is best-effort due to its undocumented flow; when it
  cannot resolve, the reporter should upload the file manually. TransferNow uses
  its public `/api/transfer/downloads/link` flow and also falls back to manual
  upload when the transfer needs a password, email or has expired.
- Progress: the worker reports `progress` and downloaded/total bytes; the story
  form and a global background-download tray show a progress bar.
- Background: downloads run in the Go worker, not in the browser, so navigating
  away or closing the page does not stop them; a restart requeues in-flight jobs.
- Retries: 3 attempts; restart requeues in-flight jobs.

Verified live: reporter login → create story → chunked mp4/mp3 upload to QNAP
(`provider: qnap_minio`) → media read-back → submit; editor verify → weight
override → close day → lock enforced → admin reopen. The test accounts/stories
and test objects were removed after verification.

## 14. Digital library / QNAP archive layout

When an editor closes a reporter's day, the Go service archives the day's stories
into the QNAP MinIO bucket `salt-stories` under a deterministic tree:

```
library/<YYYY>/<MM>/<DD>/<tv|radio|tv-radio>/<reporter>/<slug>__<short-story-id>/
  metadata.json
  script.html
  media/<video|audio|image|document>/<original-filename>
```

- `<YYYY>/<MM>/<DD>` is the story's **air date** (`story_date`).
- `<tv|radio|website|social|...>` comes from the story's platform filings, in
  the order tv, radio, website, social (e.g. `tv-radio-website-social`).
- `<reporter>` is a slug of the reporter's name (email prefix / id fallback).
- `<slug>__<short-story-id>` keeps the folder human-readable and unique.
- `metadata.json` captures the story, reporter, filings, audit totals, and the
  archived media list.
- `script.html` is the story script.
- Media is **moved** (server-side S3 copy) from the staging key into the archive;
  `story_media.storage_key` is repointed so preview/download keep working, and
  the staging object is deleted.
- Archive is idempotent: re-closing a reopened day refreshes metadata and skips
  already-archived objects.

Host path on the QNAP (MinIO wraps objects in directories with `xl.meta`; use
`mc` or the API to extract a usable file):

```
/share/CACHEDEV1_DATA/AppWrite/salt-stories/library/...
```

The **Digital Library** page (`/library`, editor/admin) lists archived stories by
date, shows the archive path, and offers per-file downloads.

## 15. Monthly pay rules

Effective rules (editable in `/payouts` → Compensation plans):

- **Per-story (default for newer reporters)**: every verified filing pays
  **TV 10,000 UGX** or **Radio 5,000 UGX**. Website and Social are also filing
  platforms with configurable rates (default **0**), so they can be tracked
  without changing TV/Radio pay until you set their rates. Below 60, this is the
  whole payment.
- **Threshold / senior presenters**: an admin assigns the *Senior threshold* plan.
  - Base mark: **60 stories** (configurable).
  - If the month's quota reaches the base mark: pay the plan's **base amount**
    (the senior retainer, set by the admin).
  - If below the base mark: **fall back to per-story pay**, exactly like newer
    reporters.
- **Quota basis**: `count` (stories) by default; can be `weight`.
- **Stale statements:** when a new approval/review changes a month’s live
  earnings, existing draft/approved statements for that reporter are marked
  `stale`. Paid statements are immutable. Stale statements must be regenerated
  before they can be approved. The payouts table shows live earnings and the
  generated statement separately.
- **Avatars:** Stories cards, Story Desk review groups and audit details show
  the reporter's `users.profile_image_url` (Google photo), with initials as a
  fallback when no image is set.
- **Media download accountability:** editors/admins can preview media during
  review but the explicit **Download** is locked until at least one filing is
  approved (or the story is archived). Reporters can always download their own
  media. The UI shows “Download after approval”; the Go endpoint enforces it.
- **WhatsApp alerts (OpenWA):** admin-managed `whatsapp_alerts` flags on
  reporters/users plus `whatsapp_outbox`. OpenWA sends plain-text Story Desk
  alerts for story reviews, pitch creation/status and reporter invites. Email/FCM
  remain the fallback. Recipients can reply STOP; admins re-enable.
- **WhatsApp contact card:** enabling alerts queues a one-time vCard named
  “Salt Media News Desk” with the gateway number, so each recipient can save it
  and see the name instead of the raw number in a 1:1 chat. Direct chats stay
  private; groups are not used for reporter/editor conversations.
- **WhatsApp pitch review:** an opted-in editor/admin can reply `APPROVED`
  or `DENIED` to the pitch alert. Quote the alert when reviewing more than one
  pitch; otherwise the latest pending alert to that staff phone is used.
  `DENIED` with no reason opens a 15-minute reason session; the staff member
  just sends the reason as the next message. `DENIED <reason>` also works.
  Self-review is blocked; the reporter receives the normal status
  email/WhatsApp.
- **WhatsApp brand header:** only the first guided-flow prompt starts with
  “Salt Media News Desk”; follow-up prompts, confirmations and review replies
  omit it.
- **WhatsApp pitch intake:** from a known reporter/staff phone, send `@pitch`
  to start the guided flow:
  1. bot asks for the title
  2. bot asks for platforms
  3. bot asks for the brief
  4. for editors/admins, bot asks who the pitch is for; reply with a
     reporter name, email or employee code, or `SELF`. Multiple matches are
     numbered for selection.
  5. pitch is created (pending for reporters, approved for staff assignments)
     and the sender gets a confirmation

  Reply `CANCEL` at any step, or `@pitch cancel`. Sessions expire after
  `WHATSAPP_PITCH_SESSION_MINUTES` (default 30). The older one-shot form
  `@pitch TV, Website: Title` + brief still works, and `@pitch template`
  returns a copy-ready template. Platforms and brief are required; `Summary:`,
  `Priority:` and `Due:` are optional. The Pitches page has **Pitch via
  WhatsApp** (starts the guided flow) and **Copy template** buttons. Pitches
  from WhatsApp are `pending`, tagged `source=whatsapp`, deduped by WhatsApp
  message id and inbound-event id. Unknown senders are ignored.
- **OpenWA operations:** `openwa-api` runs on Edge on `supabase_default`, bound
  to 127.0.0.1:2785, with `/app/data` persistent and `AUTO_START_SESSIONS=true`.
  The Go mesh worker calls `http://openwa-api:2785/api`; OpenWA posts signed
  webhooks to `http://supabase-api:8080/api/v1/openwaWebhook`.
- **Pitch decisions:** rejection requires a reason (dialog in the UI); approving,
  rejecting, assigning or resubmitting a pitch emails the affected reporter
  and/or admins/editors. Story review decisions also email the reporter even
  without a note, including the reason code.
- Email/login/invite branding uses the white Salt Media logo; the shared email
  header is red with the white logo.
- **Pitch notifications:** creating a pitch/story idea emails all admins and
  editors (except the creator) from `no-reply@saltmedia.ug` with the title,
  reporter, platforms, priority, summary/brief, due date and a Story Desk link.
- **Accounts role:** `accounts` staff can sign in to `/payouts`, see live earnings
  for every reporter, generate statements, approve drafts and mark them paid.
  Compensation-plan editing and user management remain admin-only.
- **Live payouts:** the admin payouts screen automatically loads live earnings
  for every active reporter for the selected month, merging official statements
  where they exist. **Generate statements** still creates the official drafts.
- **My Earnings:** the main card is the reporter's **Total earnings** from live
  approved filings; statement status is shown separately. "Stories counted" is
  the approved-story count used for quota, not a money amount.
- Only approved (`verified`) filings count. They count immediately; a closed
  daily audit is not required.
- A story filed to multiple platforms counts once per verified platform filing and
  pays each platform's rate. Website/Social filings also count toward the quota
  unless the plan's quota basis is `weight` and their weights are set lower/zero.

Statements snapshot the plan, counts, weight, quota, threshold result, and the
full calculation in `breakdown` JSON. Approved/paid statements are not
overwritten by a re-generate; draft/stale statements are refreshed.

## 16. Open items to confirm

1. **Senior base amount:** the *Senior threshold* plan is seeded with `base_amount = 0`.
   Set the real monthly retainer in `/payouts` → Compensation plans before approving
   threshold-met statements. The page shows a warning until it is set.
2. **Raw retention:** permanent archive holds the submitted/final master. Decide the raw
   rushes retention window (recommended 30–90 days) and whether editors can flag
   “keep raw” for investigations/legal.
3. **Attribution date:** currently the story’s intended air date (`story_date`).
4. **Transcoding:** do TV stories need broadcast-ready output, or is the raw mp4 enough?
5. **Daily cut-off:** what time next morning locks the previous day’s audit.
