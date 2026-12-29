# SaltMedia Go BFF (`salt-bff`) Migration Plan

**Status:** Implemented & verified locally (Waves 1–3 complete, 24/24 `-race` tests pass, 13/13 live shadow parity probes pass against QNAP Dart BFF; ready for Envoy cutover)
**Scope:** Replace the Dart BFF container (`packages/saltmedia_bff` / `ghcr.io/solog80/saltmedia-bff`) with a dedicated, stdlib-first **Go BFF (`salt-bff`)** across `us1`, `eu1`, and `ug` with **zero Flutter app changes** and **zero downtime**.

---

## 1. Goals & Non-Negotiable Constraints

1. **Zero Flutter app changes:** Every URL path (`/api/v1/bff/*`, `/tv`, `/tv-login`, `/healthz`), JSON envelope, HTTP status code, and cache/CORS header remains byte-compatible with shipped iOS, Android, Android TV, and Web apps.
2. **Preserve the zero-secret BFF security boundary:** Keep `salt-bff` as a **separate container** from `supabase-api` (`salt-gofn`). Public keyless/Firebase routes stay physically isolated from privileged service-role admin, database, and payment execution handlers.
3. **Reuse existing 3-node topology & CI/CD:** Same ports (`us1:8080`, `eu1:8088`, `ug:8088`), same Envoy clusters (`dart_bff`, `eu1_bff`, `ug_bff`), same `saltmedia-bff.env` env-var contract, and same GHCR + Watchtower rollout.
4. **Zero-downtime cutover & 2-second rollback:** Leverage Envoy's live CDS/LDS auto-reload (`SUPABASE_PLAN.md` §20.7) to migrate route groups incrementally and roll back in one line if any discrepancy appears.
5. **Never cache private/realtime routes:** `/api/v1/bff/chat`, `/api/v1/bff/epg?refresh=1`, auth, payments, WHEP, broadcast config/status, and radio control must always remain uncached (`DYNAMIC` / `no-store`).

---

## 2. Why Migrate (and Current Baseline)

### Baseline (Measured Dec 2026)
- **QNAP (`ug` / `nas-ts`):** `saltmedia-bff` uses **86.55 MiB RAM** (0.54% of 15.53 GiB) and **0.07% CPU** after 7 days of uptime.
- **Cloudflare edge caching verified live:** `/ondemand/catalog`, `/epg`, `/ads`, `/news/articles`, and `/redis/get/events:active` all return `cf-cache-status: HIT`; `/chat` and `/epg?refresh=1` stay `DYNAMIC`.
- **Dart stopgap already shipped (`saltmedia` commit `686e7ab`):** Shared `http.Client`, pre-encoded `Uint8List` caches for catalog/EPG/news/events, bounded RAM maps, `GO_API_URL` fix for news/Bible, SWR on news/events, and 5-minute Firebase token verification cache.

### What Go `salt-bff` Adds Beyond the Dart Stopgap
| Capability | Dart `saltmedia-bff` (Current) | Go `salt-bff` (Target) |
| :--- | :--- | :--- |
| **CPU scaling** | Single Dart isolate (1 core max; JSON/EPG work serializes on one event loop) | True multi-core goroutines across all node cores |
| **Stampede protection** | Per-endpoint manual booleans (`isRevalidating*`) | `singleflight` collapses 5,000 concurrent cold misses into **1** upstream call |
| **Cache delivery** | Pre-encoded uncompressed `Uint8List` | Lock-free `atomic.Pointer` serving pre-encoded raw + pre-gzipped `[]byte` |
| **Firebase token auth** | Outbound HTTPS call to Google Identity Toolkit (cached 5 min) | Local RSA JWT verification via cached Google JWKS/X.509 certs (**<0.1 ms**, zero outbound call on cold tokens) |
| **WHEP / WebRTC proxy** | Buffers full upstream response body in RAM | Zero-copy streaming `httputil.ReverseProxy` with pooled transport |
| **Backend stack** | Dart (BFF) + Go (`salt-gofn`, indexer, Windows agent) | **Single backend language (Go)** across all self-hosted services |
| **Container image** | Dart AOT binary + `/runtime/` libs (~25–35 MB) | Static `CGO_ENABLED=0` Go binary in `FROM scratch` (~10–15 MB) |

---

## 3. Target Architecture & Privilege Boundary

```text
  Mobile / TV / Web Apps (ZERO API keys or secrets)
                        │
                        ▼
               Cloudflare Edge CDN
         (Caches catalog, epg, ads, news, bible, events:active)
                        │
                        ▼
               Envoy Gateway (us1 :8555)
        (Geo-routes GET/HEAD by CF-IPCountry: us1 / eu1 / ug)
        (Pins POST/PUT/DELETE & device-auth writes to us1)
                        │
                        ▼
        ┌───────────────────────────────────┐
        │     salt-bff  (Go container)      │  ← Public keyless / Firebase-token allowlist
        │  us1:8080  |  eu1:8088  | ug:8088 │  ← Holds BFF env secrets (never sent to app)
        │  • Pre-encoded + gzip SWR cache   │
        │  • singleflight + pooled HTTP     │
        │  • Local Firebase JWKS verifier   │
        │  • EPG occurrence window filter   │
        │  • Persistent AMI TCP watcher     │
        └──────┬────────────┬──────────┬────┘
               │            │          │
               ▼            ▼          ▼
     Local PostgREST   salt-gofn    External Upstreams
     (us1/eu1/ug)     (us1 only)   (MediaMTX, Asterisk AMI,
     read RPCs &      Payments,     Bunny, Upstash, Joomla,
     replicated       KYC, News,    Cloudflare Purge API)
     tables           Bible, SFX
```

**Why NOT merge into `salt-gofn`:**
`salt-gofn` (`supabase-api`) executes privileged admin operations (`getUsersPaginated`, `deleteUser`, `getPaymentMetrics`, `replayOutboxDead`, direct TimescaleDB writes, Yo!/MTN API credentials). Keeping `salt-bff` as a separate binary guarantees a routing bug in a public `/api/v1/bff/*` endpoint can never accidentally expose an internal service-role handler.

---

## 4. Proposed Go Project Layout (`superbase-cluster/bff/`)

Use Go 1.25+ stdlib (`net/http` method+pattern routing) with minimal dependencies (only `golang.org/x/sync/singleflight` if desired, or a ~30-line stdlib equivalent):

```text
superbase-cluster/bff/
├── Dockerfile                    # multi-stage golang:1.25-alpine -> FROM scratch
├── go.mod
├── cmd/salt-bff/
│   └── main.go                   # env bootstrap, HTTP server, graceful shutdown, startup warmers
├── internal/
│   ├── config/config.go          # 1:1 env var loader matching existing saltmedia-bff.env
│   ├── cache/
│   │   ├── swr.go                # generic atomic SWR cache (raw + pre-gzipped []byte + singleflight)
│   │   ├── bounded.go            # bounded TTL/LRU map (news, bible, epg windows, cf remembered URLs)
│   │   └── cf_purge.go           # Cloudflare zone cache purge + legacy purge IP rate limiter
│   ├── auth/
│   │   ├── firebase.go           # local JWKS/X.509 RSA verification + Identity Toolkit fallback
│   │   ├── custom_token.go       # RS256 Firebase custom-token minter (TV device + Email OTP)
│   │   └── hmac.go               # X-Internal-Signature middleware + SFX HMAC signing
│   ├── epg/
│   │   ├── occurrence.go         # 1:1 port of packages/saltmedia_shared/lib/src/epg/epg_occurrence.dart (158 LOC)
│   │   ├── filter.go             # 1:1 port of epg_window_filter.dart
│   │   └── filter_test.go        # exact test vectors from epg_window_filter_test.dart
│   ├── ami/
│   │   ├── client.go             # Asterisk AMI TCP client (ConfBridge list/mute/originate/hangup)
│   │   └── watcher.go            # persistent AMI event watcher + single-writer PostgREST sync
│   ├── sessions/
│   │   ├── store.go              # session store interface (Upstash Redis / Postgres UNLOGGED / memory)
│   │   ├── tv_auth.go            # TV QR device login flow + embedded /tv-login HTML
│   │   └── email_otp.go          # Email OTP request/verify + Go mesh SMTP relay
│   ├── handlers/
│   │   ├── catalog.go            # /ondemand/catalog, /share/show/{id}, /ondemand/purge-cache*
│   │   ├── epg.go                # /epg, /epg/purge-cache
│   │   ├── ads_chat.go           # /ads, /chat (chat strictly uncached)
│   │   ├── news.go               # /news/articles, /news/article, /news/menu, /news/purge-cache
│   │   ├── bible.go              # /bible/chapter, /bible/compare
│   │   ├── payments.go           # /payments/yo/*, /payments/momo/* -> salt-gofn
│   │   ├── media.go              # /sfx/sign, /streams/{id}, /bunny/collections, /whep/*, /return-feed/status
│   │   ├── redis_events.go       # /redis/{cmd}/{key}, /redis/set/{key} (events:active mesh + SWR)
│   │   ├── broadcast.go          # /broadcast/config (GET/POST w/ admin locks), /broadcast/status
│   │   └── radio.go              # /radio/participants, /radio/presenters, /radio/mute, /radio/comrex
│   └── templates/
│       ├── tv_login.html         # //go:embed phone approval page
│       └── share_show.html       # //go:embed Open Graph share landing page
└── tools/
    └── parity-diff/main.go       # automated Dart (:8080) vs Go (:8089) response & header diff tool
```

---

## 5. Complete Route & Contract Inventory (41 Routes)

Every route below must preserve the exact path, method, auth requirement, status codes, JSON keys, and caching behavior of `packages/saltmedia_bff/bin/server.dart`.

### Group A — High-Traffic Public Reads & Cache Purges (Wave 1)
| Method & Route | Auth | `Cache-Control` / CF Rule | Upstream & Notes |
| :--- | :--- | :--- | :--- |
| `GET /healthz` | None | `no-store` | `{"status":"ok","service":"saltmedia-bff","timestamp":"..."}` |
| `GET /api/v1/bff/ondemand/catalog` | None | `public, max-age=0, s-maxage=30, stale-while-revalidate=30` | 30s SWR RAM → PostgREST `get_on_demand_catalog` → Upstash → Firebase CF |
| `POST /api/v1/bff/ondemand/purge-cache` | Legacy IP cooldown | `no-store` | Clears catalog RAM + CF purge (5-min IP rate limit) |
| `POST /api/v1/bff/ondemand/purge-cache-admin` | CF Access / Admin | `no-store` | Clears catalog RAM + CF purge (no IP limit) |
| `GET /api/v1/bff/share/show/{showId}` | None | `public` | Open Graph HTML page built from cached catalog |
| `GET /api/v1/bff/epg` | None | `s-maxage=60, swr=60` (`no-store` if `refresh=1\|true`) | 5m SWR RAM (`get_epg_full` + `get_today_epg`) + `?from=&to=` occurrence filter |
| `POST /api/v1/bff/epg/purge-cache` | Admin | `no-store` | Clears EPG + window caches + CF purge |
| `GET /api/v1/bff/ads` | None | `public, max-age=0, s-maxage=30, stale-while-revalidate=30` | PostgREST `ads_api?status=eq.active&order=priority.desc`, optional `?placement=` |
| `GET /api/v1/bff/news/articles` | None | `public, max-age=0, s-maxage=60, stale-while-revalidate=60` | 5m SWR RAM → `GO_API_URL/getNewsArticles` → `edge.solofx.net` fallback |
| `GET /api/v1/bff/news/article` | None | `public, max-age=0, s-maxage=60, stale-while-revalidate=60` | 5m SWR RAM → `GO_API_URL/getNewsArticle` → `edge.solofx.net` fallback |
| `GET /api/v1/bff/news/menu` | None | `public, max-age=0, s-maxage=60, stale-while-revalidate=60` | 5m SWR RAM → Joomla categories API + static fallback |
| `POST /api/v1/bff/news/purge-cache` | Admin | `no-store` | Clears news RAM + CF purge |
| `GET /api/v1/bff/bible/chapter` | None | `public, max-age=0, s-maxage=43200, stale-while-revalidate=3600` | 12h bounded RAM → `GO_API_URL/searchBible` → jsDelivr CDN + verse dedupe/sort |
| `GET /api/v1/bff/bible/compare` | None | `public, max-age=0, s-maxage=43200, stale-while-revalidate=3600` | Parallel `errgroup` fetch of `version1` & `version2`, merged by verse number |
| `GET /api/v1/bff/redis/get/events:active` | None | `public, max-age=0, s-maxage=30, stale-while-revalidate=30` | 30s SWR RAM → PostgREST `public.events` → Upstash failover |

### Group B — Uncached Proxies, Payments & Media (Wave 2)
| Method & Route | Auth | Caching | Upstream & Notes |
| :--- | :--- | :--- | :--- |
| `GET /api/v1/bff/chat` | None | **NEVER CACHED** (`DYNAMIC`) | PostgREST `chat_messages` by `roomId` + `limit` |
| `POST /api/v1/bff/payments/yo/initiate` | Keyless | `no-store` | Proxy → `GO_API_URL/initiateYoDeposit` w/ `MESH_SERVICE_KEY` + `x-client-ip` |
| `POST /api/v1/bff/payments/yo/status` | Keyless | `no-store` | Proxy → `GO_API_URL/checkYoTransactionStatus` |
| `POST /api/v1/bff/payments/yo/kyc` | Keyless | `no-store` | Proxy → `GO_API_URL/getMsisdnKycInfo` |
| `POST /api/v1/bff/payments/momo/initiate` | Keyless | `no-store` | Proxy → `GO_API_URL/initiateMomoPayment` |
| `POST /api/v1/bff/payments/momo/status` | Keyless | `no-store` | Proxy → `GO_API_URL/checkMomoPaymentStatus` |
| `POST /api/v1/bff/sfx/sign` | Keyless | `no-store` | HMAC-SHA256 expiring playback URL signing (`SFX_SIGN_KEY`) |
| `GET /api/v1/bff/streams/{streamId}` | HMAC | `no-store` | Internal stream lookup + fallback Salt TV 1 / 2 manifests |
| `GET /api/v1/bff/bunny/collections` | Keyless | `no-store` | Bunny.net Video Library API (`BUNNY_ACCESS_KEY`) |
| `GET /api/v1/bff/redis/{command}/{key}` | Keyless | **NEVER CACHED** *(except `get/events:active`)* | Upstash Redis REST proxy (`UPSTASH_REDIS_REST_TOKEN`) |
| `POST /api/v1/bff/redis/set/{key}` | Keyless | `no-store` | Upstash SET proxy; if `events:active`, clears RAM + purges CF URL |
| `OPTIONS/GET/POST/PATCH/DELETE /api/v1/bff/whep/{path...}` | Keyless | `no-store` | Streaming `httputil.ReverseProxy` → `MEDIAMTX_WHEP_ORIGIN`; preserve `Link: ..., <...>` spacing & `Location` rewrite |
| `GET /api/v1/bff/return-feed/status` | Firebase ID token | `no-store` | MediaMTX `/v3/paths/list` readiness check |

### Group C — Stateful Auth, Broadcast Config & Studio Radio AMI (Wave 3)
| Method & Route | Auth | Caching | Upstream & Notes |
| :--- | :--- | :--- | :--- |
| `POST /api/v1/bff/auth/device/start` | None | `no-store` | Creates 10-min TV device session (`deviceSecret`, `userCode`, QR URL) |
| `POST /api/v1/bff/auth/device/poll` | `deviceSecret` | `no-store` | Returns `pending` / `approved` (+ Firebase custom token) / `expired` |
| `POST /api/v1/bff/auth/device/approve` | Firebase ID token (non-anon) | `no-store` | Binds code to Firebase UID & mints RS256 custom token |
| `GET /tv-login` & `GET /tv` | None | `no-store` | Phone approval HTML page (`/tv` redirects to `/tv-login`) |
| `POST /api/v1/bff/auth/otp/request` | None | `no-store` | Generates OTP, emails via `GO_API_URL` (`EMAIL_RELAY_KEY`) |
| `POST /api/v1/bff/auth/otp/verify` | None | `no-store` | Verifies OTP, mints Firebase custom token |
| `GET /api/v1/bff/broadcast/config` | Firebase ID token | `no-store` | Reads `broadcast_config` (`tv`, `radio`) for UID |
| `POST /api/v1/bff/broadcast/config` | Firebase ID token | `no-store` | Deep-merges config while enforcing admin `locks` |
| `POST /api/v1/bff/broadcast/status` | Firebase ID token | `no-store` | Upserts field broadcaster telemetry into `broadcast_status` |
| `GET /api/v1/bff/radio/participants` | `x-radio-key` | `no-store` | AMI ConfBridge participants + stale duplicate hangup |
| `GET /api/v1/bff/radio/presenters` | Firebase ID token | `no-store` | Live presenters (AMI on `us1`, replicated `radio_conference_state` on `eu1`/`ug`) enriched with avatar/name |
| `POST /api/v1/bff/radio/mute` | `x-radio-key` | `no-store` | AMI ConfBridgeMute / ConfBridgeUnmute |
| `POST /api/v1/bff/radio/comrex` | `x-radio-key` | `no-store` | Originate / hangup `PJSIP/station` studio leg with `ASTERISK_STUDIO_LABEL` |

---

## 6. Environment Variables Parity

`salt-bff` MUST read the **exact same environment variables** as `saltmedia-bff` so existing node `.env` files (`saltmedia-bff.env` on `us1`, `eu1`, `ug`) require **zero edits** on cutover:

- **Core & Mesh:** `PORT`, `GO_MESH_URL`, `GO_API_URL`, `MESH_REST_URL`, `MESH_SERVICE_KEY`, `SERVICE_ROLE_KEY`, `INTERNAL_HMAC_SECRET`, `PUBLIC_BFF_URL`
- **Cache & Edge:** `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_ZONE_ID`, `UPSTASH_REDIS_REST_URL`, `UPSTASH_REDIS_REST_TOKEN`
- **Media:** `SFX_SIGN_KEY`, `BUNNY_ACCESS_KEY`, `BUNNY_LIBRARY_ID`, `MEDIAMTX_WHEP_ORIGIN`, `MEDIAMTX_API_ORIGIN`
- **Firebase & Auth:** `FIREBASE_PROJECT_ID`, `FIREBASE_WEB_API_KEY`, `FIREBASE_AUTH_DOMAIN`, `FIREBASE_WEB_APP_ID`, `FIREBASE_SERVICE_ACCOUNT_JSON`, `FIREBASE_SERVICE_ACCOUNT_EMAIL`, `FIREBASE_SERVICE_ACCOUNT_PRIVATE_KEY`, `EMAIL_RELAY_KEY`
- **Asterisk / Radio:** `ASTERISK_AMI_HOST`, `ASTERISK_AMI_PORT`, `ASTERISK_AMI_USER`, `ASTERISK_AMI_SECRET`, `ASTERISK_CONFERENCE`, `ASTERISK_CONFERENCE_BRIDGE`, `ASTERISK_CONFERENCE_USER`, `ASTERISK_COMREX_ENDPOINT`, `ASTERISK_STUDIO_LABEL`, `RADIO_CONTROL_KEY`, `RADIO_REALTIME_SYNC`

---

## 7. Key Implementation Details for Go `salt-bff`

1. **Shared `http.Transport`:**
   Configure one pooled `*http.Client` (`MaxIdleConns: 200`, `MaxIdleConnsPerHost: 50`, `IdleConnTimeout: 90 * time.Second`, `ForceAttemptHTTP2: true`) shared across all handlers. Never use `http.DefaultTransport` defaults (`MaxIdleConnsPerHost: 2`), which cap concurrency per upstream.
2. **Zero-Allocation SWR Cache (`internal/cache/swr.go`):**
   - Store `struct { Raw []byte; Gzip []byte; CachedAt time.Time }` behind `atomic.Pointer`.
   - On hit: if client sends `Accept-Encoding: gzip` and `len(Raw) > 1024`, write `Gzip` directly with `Content-Encoding: gzip` + `Vary: Accept-Encoding`; otherwise write `Raw`.
   - On stale hit: return cached bytes immediately (`x-cache: BFF-RAM-STALE`) and launch background refresh guarded by `singleflight.Group` so only 1 goroutine hits upstream.
3. **Local Firebase JWT Verification (`internal/auth/firebase.go`):**
   - Fetch and cache `https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com` respecting its `Cache-Control: max-age=...` header.
   - Verify RS256 signature, `iss == "https://securetoken.google.com/" + projectID`, `aud == projectID`, `exp > now`, `iat <= now`, non-empty `sub` locally in **<0.1 ms** using Go stdlib `crypto/rsa` + `crypto/x509` (zero external JWT crate needed).
   - Keep Identity Toolkit lookup as an optional fallback only if cert fetch fails.
4. **EPG Occurrence Parity (`internal/epg/`):**
   - Port `packages/saltmedia_shared/lib/src/epg/epg_occurrence.dart` (158 lines) and `packages/saltmedia_bff/lib/services/epg_window_filter.dart` (59 lines) verbatim.
   - Port all 5 test cases from `packages/saltmedia_bff/test/epg_window_filter_test.dart` (New York Friday DST, EAT Saturday overnight crossover, radio metadata preservation, active event absolute timestamps, empty window) and require 100% pass in `go test ./...`.
5. **TV Device & Email OTP Session Persistence (Optional Upgrade):**
   - Today sessions fall back to process RAM when Upstash isn't configured (`SUPABASE_PLAN.md` §21.5).
   - Adding a Postgres `UNLOGGED` table backend (`public.bff_sessions`, same pattern as `public.rate_limits` in §24) lets device-auth & OTP sessions survive container restarts without needing Upstash.
6. **Single-Writer AMI Sync Guard:**
   - Preserve the `RADIO_REALTIME_SYNC` rule: only `us1` runs the persistent AMI event watcher and writes `radio_conference_state`; `eu1` and `ug` stay read-only and read the replicated snapshot from local PostgREST.

---

## 8. Phased Zero-Downtime Rollout Plan

### Phase 0 — Build & Shadow Parity Verification (No Production Traffic)
1. Scaffold `superbase-cluster/bff/` and implement Group A + B + C handlers with unit tests (`go test -race ./...`).
2. Run `salt-bff` alongside `saltmedia-bff` on `us1` on port `:8089` using the exact same `/home/customer/saltmedia-bff.env` (with `PORT=8089` and `RADIO_REALTIME_SYNC=false` during shadow testing so it doesn't race on AMI).
3. Run `tools/parity-diff` comparing `http://127.0.0.1:8080` (Dart) vs `http://127.0.0.1:8089` (Go) across every GET/POST endpoint:
   - Assert identical HTTP status codes.
   - Assert identical JSON keys, value types, show counts, EPG program counts, and Bible verse ordering.
   - Assert identical `cache-control` headers (including `no-store` on `epg?refresh=1`, absent on `/chat`, `s-maxage=30` on `events:active`).

### Phase 1 — Envoy Strangler Cutover: Read Routes (Wave 1)
1. Add a `go_bff` cluster in `replica-configs/us1/envoy-cds.yaml` pointing at `salt-bff:8089` (us1).
2. Add specific route matches in `lds.template.yaml` *above* `/api/v1/bff/*` for Wave 1 routes (`catalog`, `epg`, `ads`, `news/*`, `bible/*`, `redis/get/events:active`, `share/show/*`). Envoy hot-reloads in 2 seconds.
3. Monitor for 24–48 hours (error rate, `x-envoy-upstream-service-time`, Grafana CPU/RAM, Cloudflare `HIT` ratio).

### Phase 2 — Envoy Cutover: Proxies & Payments (Wave 2)
1. Route `payments/*`, `whep/*`, `sfx/sign`, `streams/*`, `chat`, `bunny/*`, `redis/*`, `return-feed/status` to `go_bff`.
2. Smoke-test a live Yo! KYC lookup, MTN MoMo status check, live chat load, and MediaMTX WHEP preview in the admin dashboard.

### Phase 3 — Full Swap & 3-Node Watchtower Rollout (Wave 3)
1. Enable `RADIO_REALTIME_SYNC` on `salt-bff` (us1), stop Dart `saltmedia-bff` on `us1`, and bind `salt-bff` to `:8080`.
2. Add `.github/workflows/go-bff-image.yml` in `superbase-cluster` publishing `ghcr.io/solog80/salt-bff:latest` (or publish directly to `ghcr.io/solog80/saltmedia-bff:latest` once ready so Watchtower updates `us1`, `eu1`, and `ug` automatically in ~60 seconds).
3. Remove temporary Wave 1/2 split routes from Envoy so all `/api/v1/bff/*` traffic cleanly flows through `dart_bff` / `eu1_bff` / `ug_bff` (renamed `us1_bff` / `eu1_bff` / `ug_bff` optionally in a cleanup commit).
4. Keep the Dart `saltmedia-bff` image tag (`sha-<last-dart-commit>`) pinned in GHCR for 30 days as a cold rollback target.

---

## 9. Verification & Load Testing Checklist

### Functional Smoke Tests (Post-Cutover)
- [ ] `GET /healthz` → `200` on `us1`, `eu1`, `ug`
- [ ] `GET /api/v1/bff/ondemand/catalog` → `200`, `cf-cache-status: HIT`, full show + seasons payload (`~77 KB`)
- [ ] `GET /api/v1/bff/epg?from=...&to=...` → `200`, `cf-cache-status: HIT`; `&refresh=1` → `DYNAMIC` + `no-store`
- [ ] `GET /api/v1/bff/redis/get/events:active` → `200`, `cf-cache-status: HIT`, `s-maxage=30`
- [ ] `GET /api/v1/bff/chat?roomId=salt_tv_one&limit=5` → `200`, `cf-cache-status: DYNAMIC` (never cached)
- [ ] `GET /api/v1/bff/news/articles?limit=5&offset=0` → `200`, `cf-cache-status: HIT`
- [ ] `GET /api/v1/bff/bible/compare?version1=lg-olcb&version2=en-kjv&book=john&chapter=3` → `200`, paired verses
- [ ] TV device login (`/auth/device/start` → `/tv-login` → `/approve` → `/poll`) succeeds end-to-end
- [ ] Email OTP (`/auth/otp/request` → `/verify`) delivers email & returns valid custom token
- [ ] Payments (`/payments/yo/kyc`, `/payments/momo/status`) return identical JSON without client keys
- [ ] Radio presenter directory (`/radio/presenters`) & mute/comrex control work on `us1`, `eu1`, `ug`

### 5,000-User Burst Benchmark (Before Retiring Dart)
Run directly against `salt-bff` on `us1` or `ug` (bypassing Cloudflare to measure raw origin headroom):
```sh
# 5,000 requests at 500 concurrency against RAM-cached catalog & EPG
hey -n 5000 -c 500 "http://100.116.185.70:8088/api/v1/bff/ondemand/catalog"
hey -n 5000 -c 500 "http://100.116.185.70:8088/api/v1/bff/epg?from=2026-12-28T21:00:00.000Z&to=2026-12-29T21:00:00.000Z"
```
**Target:** `p99 < 50 ms`, `0` non-200 responses, `< 60 MiB` RSS on QNAP under burst.

### Instant Rollback Procedure
- **During Waves 1–2:** Revert the route lines in `replica-configs/us1/envoy-lds.template.yaml` → Envoy auto-reloads back to Dart in 2 seconds.
- **After Wave 3:** Recreate container from `ghcr.io/solog80/saltmedia-bff:sha-<last-dart-commit>` with the unchanged `--env-file`.
