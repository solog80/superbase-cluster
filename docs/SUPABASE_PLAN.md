# SALT TV — Multi-Region Supabase on 5 Nodes: Build Plan

Successor to `BUILD_PLAN.md` (Appwrite). We are replacing Appwrite with **self-hosted
Supabase**. This is the going-forward source of truth for the database/API/backup layer.

**Decisions (LOCKED):**
- **Write primary = us1 / Edge** (Supabase already deployed & verified live).
- **Redundancy pattern = Standby + Backups** (single writable primary + one async
  streaming standby for failover + WAL-G backups to an off-region target).
- No per-region read/write split (Supabase's API layer is write-coupled to one Postgres;
  a streaming replica is read-only — the Appwrite pgpool model does not translate).
- Geo-routing + CDN for read speed (single API still round-trips to primary, but public
  GETs are CDN-cached).
- **Canonical domain: `edge.solofx.net`** (DNS record = mirror of `us1-edge.solofx.net`;
  Supabase public URLs set to `https://edge.solofx.net`).

---

## 1. Node Roles

| Node | SSH host | Public IP | Tailscale | Role |
|---|---|---|---|---|
| **us1** | `Edge` | 198.204.224.170 | 100.74.77.39 | **PRIMARY** — full Supabase stack |
| **eu1** | `origin-contabo` | 158.220.126.145 | 100.116.100.32 | **READ REPLICA + read-only REST API (Europe)** |
| **ug** | `nas-ts` (QNAP) | 192.168.0.112 / TS | 100.116.185.70 | **READ REPLICA + read-only REST API** + MinIO backup store |
| **us2** | `Edge2` | 142.54.173.186 | 100.82.159.75 | **READ REPLICA + read-only REST API (US #2)** |
| **eu2** | `origin2-salt2` | 75.119.149.43 | 100.99.30.100 | **READ REPLICA + read-only REST API (Europe #2)** |

All server-to-server traffic (replication + backups) flows over **Tailscale** — no
firewall holes, no public exposure of Postgres.

---

## 2. Current State (what's done)

| Piece | Status |
|---|---|
| **Supabase on us1/Edge** (full stack) | ✅ live & verified end-to-end |
| Envoy API gateway `:8555` (Studio + REST + Auth + Storage + Realtime) | ✅ verified (read via REST 200) |
| Supavisor pooler `:55432` (DB access), tenant `supabase` | ✅ verified (CREATE/INSERT/COMMIT) |
| WAL-G bundled in `supabase/postgres` image (`/home/wal-g`) | ✅ present |
| Replication readiness | ✅ **`max_wal_senders=20`, `max_replication_slots=10`, `max_slot_wal_keep_size=16GB`** on us1 primary + all 4 replicas (`wal-g.conf` on each). ⚠️ Slot retention was 512MB (too low — silent slot invalidation, forcing re-clones); raised to 16GB. |
| Raw Postgres host-port exposure for `pg_basebackup` | ✅ `100.74.77.39:55433 → 55432` (tailnet only) |
| **QNAP read replica** (`supabase-replica` on ug) | ✅ **re-cloned Aug 2026 after outage** — streaming, caught up (≤5s lag), `100.116.185.70:55432` |
| **QNAP read API** (`supabase-rest-proxy` `:5556`) | ✅ nginx `/rest/v1/` → local PostgREST `:5555`; `varnish-ug` `:5558` is the QuObjects/S3 cache, **not** REST |
| WAL-G continuous archiving → QNAP MinIO | ⚠️ configured (backup-push **still deferred**) — **TODO: enable so replicas can recover without re-clone** |
| Tailscale tailnet (all 5 nodes joined) | ✅ per BUILD_PLAN Phase A |
| **Supabase Realtime** (postgres_changes) | ✅ **enabled** — `epg_programs/epg_stations/tv_shows/seasons/episodes/ads/events` published to `supabase_realtime`; websocket through Varnish fixed (`return pipe` + `vcl_pipe`) |
| **App read path** | ✅ **moved to `/rest/v1` RPCs** (CDN-cached + geo-routed) — see §2.5 |
| **Cross-region failover** | ✅ **cascading priorities** in envoy geo clusters — see §2.6 |
| **SFX video delivery** | ✅ **signing on the Go mesh + CF edge cache** for `objects.solofx.net` — see §15 |
| **us1/Edge security hardening** | ✅ **firewall + SSH + fail2ban** — see §16. DB/admin ports now Tailscale-only; public web/streaming/payment untouched. ❗ **Ufw NOT enabled** (would flush Docker's FORWARD chain) |
| **Dart BFF Gateway** | ✅ **deployed on us1/Edge, eu1, and ug** — Server-Driven UI at `/api/v1/bff/layout/home` (2ms latency) + HMAC security handshake; Edge Envoy geo-routes BFF GET/HEAD requests by `CF-IPCountry` — see §20–21 |

### Replication plumbing (us1 → ug)
- Replicator role: `replicator` / password in `.env` (`REPLICATOR_PASSWORD`).
- `pg_hba.conf` (mounted at `/etc/postgresql/pg_hba.conf`): replication allowed from tailnet `100.64.0.0/10` and docker bridge `172.16.0.0/12`.
- Replication slot: `qnap_replica_slot2` (physical; `qnap_replica_slot` was invalidated and dropped).
- QNAP replica: `supabase/postgres:17.6.1.136`, data on docker volume `supabase-replica-pgdata-v2` (`/var/lib/postgresql/data`; old `supabase-replica-pgdata` retained as fallback), `hot_standby=on` via mounted `wal-g.conf` override, listens on tailnet `100.116.185.70:55432`.

### eu1 read replica + read API (Europe) ✅
- `supabase-replica` on eu1: streaming replica from us1 (slot `eu1_replica_slot`), hot_standby=on, `100.116.100.32:55432`.
- `supabase-rest-replica` (PostgREST → eu1 replica, `127.0.0.1:5555`) + `supabase-rest-proxy` (nginx `/rest/v1/` strip, `127.0.0.1:5556`).
- Envoy geo-routing on us1: `CF-IPCountry` EU set (`DE FR GB IT ES NL BE AT CH SE NO DK FI PL CZ IE PT GR HU RO BG HR SK SI LT LV EE UA`) → cluster `eu1_rest` (`100.116.100.32:5556`).

### eu2 read replica + read API (Europe #2) ✅
- `supabase-replica` on eu2: streaming replica from us1 (slot `eu2_replica_slot`), hot_standby=on, `100.99.30.100:55432`.
- `supabase-rest-replica` (PostgREST → eu2 replica, `127.0.0.1:5555`) + `supabase-rest-proxy` (nginx `/rest/v1/`, `127.0.0.1:5556`).
  - Note: eu2 containers couldn't reach the tailnet IP (bridge→host routing), so PostgREST points at the replica container IP `172.17.0.10:5432` directly.
- **EU redundancy**: `eu1_rest` cluster now has **two endpoints** (eu1 + eu2, round-robin + health failover). EU reads split across both.

### us2 read replica + read API (US #2) ✅
- `supabase-replica` on us2: streaming replica (slot `us2_replica_slot`), `100.82.159.75:55432`.
- `supabase-rest-replica` (PostgREST → us2 replica, `127.0.0.1:5555`) + `supabase-rest-proxy` (nginx, `127.0.0.1:5556`).
- **US redundancy**: us2 added as 2nd endpoint in the Envoy `rest` cluster → US reads round-robin us1 (local) + us2, health-checked. us2 nginx proxies all paths (the `rest` route does `prefix_rewrite: /`, so it receives `/hello` not `/rest/v1/hello`). Writes (POST/PUT/PATCH/DELETE) are pinned to the **`us1_rest`** cluster (primary only) via the `rest-v1-write` route — never to replicas.

### Geo-routing summary (verified)
| CF-IPCountry | Read backend |
|---|---|
| Africa (UG KE TZ ...) | ug (QNAP) |
| Europe (DE FR GB ...) | eu1 **+ eu2** (load-balanced, fails over) |
| US/rest | us1 **+ us2** (load-balanced, fails over) |

### Read path migration (Aug 2026) ✅ — app reads via /rest/v1
The Flutter app's catalog reads (EPG, on-demand, ads, events) now hit **`/rest/v1`** RPC functions instead of the Go service `/api/v1`, so they flow through **CF cache → Varnish → geo-routed replica**, offloading us1. The Go service remains for writes/admin/logic.

- **RPC functions on the primary** (`functions/superbase/migrations/006_read_views.sql`):
  - `get_today_epg()` → `{data:{tv:{<station>:{...}}, radio:{...}}}` (today-only + midnight-crossover, replicates Go `buildEPGPayload`)
  - `get_on_demand_catalog()` → `{data:{shows:[{...,seasons:[{...,episodes:[]}]}]}}` (published-only at every level)
  - `get_events_payload()` → `{events:[...]}`
  - Ads use the existing `ads_api` view (`/rest/v1/ads_api?status=eq.active&order=priority.desc`)
- **App side**: `lib/services/mesh_api_service.dart` reads `/rest/v1/rpc/*` + `ads_api` with the same JSON shapes the app already parses (no provider changes).
- **Why RPCs, not views**: PostgREST v14 does **not** expose newly-created views through the Supavisor pooler (`PGRST205` / not in schema cache), while RPC functions appear after `NOTIFY pgrst, 'reload schema'`. Use RPCs for new read objects.
- **Replicas need PostgREST restart after DDL** (schema cache) — see Gotcha #7; the RPCs must exist on every replica's PostgREST (they replicate via WAL, then `supabase-rest-replica` restart).
- **Read-your-writes**: envoy `rest-v1-svc-read` route pins **service-role** reads to `us1_rest` (primary only), so admin edits → reads stay consistent regardless of replica lag.

### Cross-region failover (Aug 2026) ✅ — cascading priorities
Envoy geo clusters cascade to **any surviving region** via `priority` levels. Envoy only moves up a priority when all lower-priority endpoints are unhealthy.

| Cluster | prio 0 | prio 1 | prio 2 |
|---|---|---|---|
| **US (`rest`)** | us1 (`rest:3000`) + us2 (`100.82.159.75:5557`) | eu1 + eu2 | ug |
| **EU (`eu1_rest`)** | eu1 (`100.116.100.32:5557`) + eu2 (`100.99.30.100:5557`) | ug | us1 + us2 |
| **UG (`ug_rest`)** | ug (`100.116.185.70:5556`) | eu1 + eu2 | us1 + us2 |

- Live-verified: stopping QNAP's REST API (`supabase-rest-proxy`, `:5556`) → UG traffic still 200 (failed over to EU); restart → served locally again.
- Health checks: `http_health_check /` (US), `tcp_health_check` (EU/UG). Config in `volumes/api/envoy/cds.yaml`.

### QNAP read-only REST API (geo-routing) ✅
- `supabase-rest-replica`: `postgrest/postgrest:v14.12` → local replica (`127.0.0.1:5555`), same JWT_SECRET + anon key as us1. Reads only (replica is read-only).
- **Read API served by `supabase-rest-proxy`** (nginx, host network, listen `:5556`): `/rest/v1/` → PostgREST (`127.0.0.1:5555`), `/` → Studio (`127.0.0.1:5557`). Envoy `ug_rest` targets `100.116.185.70:5556`.
  - `varnish-ug` (`:5558`) is a **separate QuObjects/S3 cache** (posters/sprites/HLS), **not** the REST API — never repoint REST at `:5558`.
  - ⚠️ The S3-cache VCL was wiped during the Aug 2026 outage (bind-mount path emptied); restore from `replica-configs/ug/varnish-ug.default.vcl`.
- **Studio on ug** ✅: `supabase-postgres-meta` (`supabase-meta-ug`) + `supabase/studio` (`supabase-studio-ug`, `127.0.0.1:5557`) pointed at the replica; nginx serves `/` → Studio with basic auth (admin/dashboard pw), `/rest/v1/` → read API.
- **Geo-routing** (Tailscale-native, single CF origin at us1): Envoy on us1 routes `GET/HEAD /rest/v1/*` with `CF-IPCountry` ∈ EU/Africa → cluster `ug_rest` (`100.116.185.70:5556`, over the Tailscale mesh). All **writes/auth/storage/realtime → us1** (replica is read-only; storage files live on us1). `edge.solofx.net` → us1 only; no ug tunnel required for geo-routing.
  - Files: `volumes/api/envoy/cds.yaml` (cluster `ug_rest`) + `lds.template.yaml` (route `rest-v1-geo-ug`, added to Lua `PROTECTED_ROUTES`).

### Cloudflare entry + caching (free tier) ✅
- **Tunnel `edge-us1`** on us1 (cloudflared systemd service): `edge.solofx.net` → `http://localhost:8555`. DNS: `edge.solofx.net` CNAME → `e30a6a5c-69d1-4ba6-8e09-2392f300df95.cfargotunnel.com` (proxied).
- **Metadata Worker `edge-cache`** on `edge.solofx.net/.well-known/*`: serves Android/iOS Digital Asset Links (`assetlinks.json`, `apple-app-site-association`).
- **Native Tunnel Bypass for API Traffic**: All `/api/v1/*`, `/rest/v1/*`, and `/storage/v1/*` traffic bypasses Workers completely, passing directly through Cloudflare Tunnel (`edge-us1`) to Envoy on port 8555 with 0 Cloudflare Worker costs.
- ⚠️ **CAUTION**: Do NOT attach `edge-cache` worker to wildcard `edge.solofx.net/*`. Keep pattern scoped to `edge.solofx.net/.well-known/*` so API calls bypass Workers natively.

---

## 3. Architecture (target)

```
        GeoDNS / Cloudflare (geo-routes + CDN for GET)
                         │
        ┌────────────────┼─────────────────────────────┐
     nearest region API  │                             │
   (single API today: us1)                             │
                         ▼                             │
   ┌─────────── us1 PRIMARY ───────────┐               │
   │  Envoy :8555 → Studio/REST/Auth    │               │
   │  /Storage/Realtime/Functions       │               │
   │  Postgres (supabase-db) :55432     │               │
   │        │  streaming WAL ─────┐     │               │
   └────────┼─────────────────────┼─────┘               │
            │                     │                     │
            ▼                     ▼                     │
   ┌── eu1 STANDBY ──┐   ┌─ ug BACKUP ──┐              │
   │ supabase-db      │   │ MinIO        │◄─ WAL-G      │
   │ async replica    │   │ (off-region) │   (PITR)     │
   │ (failover target)│   └──────────────┘              │
   └─────────────────┘                                  │
   us2: Observability (Grafana/Loki)                    │
   eu2: optional 2nd standby                            │
```

- **Writes:** always → us1 primary.
- **Reads:** API + CDN; on failover → eu1.
- **DR:** WAL-G PITR backups to QNAP MinIO, independent of us1.

---

## 4. Build Steps

### Phase 0 — Baseline ✅ (done)
Full Supabase on us1/Edge verified end-to-end (see BUILD_PLAN §2).

### Phase 1 — Replication plumbing (us1)
- [ ] Expose raw Postgres over **Tailscale only** for `pg_basebackup`:
      add host port to the `db` service → `100.74.77.39:55433:55432`
      (55433 avoids the litellm `0.0.0.0:5432` binding; container internal port is 55432).
- [ ] Add `pg_hba.conf` entry allowing `replication` + tailnet CIDR `100.64.0.0/10`
      (via `/etc/postgresql-custom` / the `db-config` volume; authenticate with a password,
      do not trust).
- [ ] Create a dedicated `replicator` role (`LOGIN REPLICATION`) with a strong password,
      and store the password in the standby's config.
- [ ] Recreate only the `db` container to apply the port + conf (`docker-compose up -d db`);
      verify data persists (it lives in `./volumes/db/data`).
- [ ] Verify from eu1: `pg_basebackup --host=100.74.77.39 --port=55433` connects.

### Phase 2 — Backups: WAL-G → QNAP MinIO (us1 + ug)
- [ ] On **ug/QNAP**: create a dedicated MinIO bucket (e.g. `supabase-backups`) +
      an access key (via existing MinIO on QNAP; the BUILD_PLAN already targets QNAP MinIO).
- [ ] On **us1** Supabase db: configure WAL-G continuous archiving via
      `/etc/postgresql-custom/wal-g.conf` + postgres config:
      - `archive_mode = on`
      - `archive_command = wal-g wal-push %p`
      - WAL-G env: `WALG_S3_PREFIX=s3://supabase-backups/us1`,
        `WALG_S3_ENDPOINT=<qnap-minio-tailscale>:9000`,
        `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`,
        `WALG_S3_FORCE_PATH_STYLE=true`, `WALG_LIBSODIUM_KEY=<random>` (encryption).
- [ ] Schedule periodic full backups: `wal-g backup-push $PGDATA`
      (cron/host job or a small sidecar container) — daily full + continuous WAL = PITR.
- [ ] **Test a restore** to a throwaway container on us2 from QNAP MinIO
      (`wal-g backup-fetch` + replay WAL) — prove DR works before relying on it.

### Phase 3 — Async streaming standby (eu1)
- [ ] On **eu1**: run the **same** `supabase/postgres:17.6.1.136` image (so extensions/roles
      match on promotion), internal port 55432, data in a persistent volume.
- [ ] Initial clone from us1 over Tailscale:
      `pg_basebackup -h 100.74.77.39 -p 55433 -U replicator -D <data> -R -S eu1_slot -X stream`
      (`-R` writes `standby.signal` + primary_conninfo; `-S` creates `eu1_slot`).
- [ ] Point `primary_conninfo` at the Tailscale IP; confirm `pg_is_in_recovery = t` and
      replay lag ≈ 0.
- [ ] **Pre-stage the full compose** on eu1 (services stopped or `profiles`-gated) so that
      failover = promote DB + `docker-compose up -d` + repoint DNS (minutes, not hours).
- [ ] Health check: WAL lag alert (e.g. `pg_stat_replication` / Prometheus exporter on us2).

### Phase 4 — Failover runbook (us1 → eu1)
Documented, tested procedure:
1. Confirm us1 is down (or maintenance window).
2. On eu1 standby: promote → `SELECT pg_promote();` (or `pg_ctl promote`).
3. Bring up the full Supabase stack on eu1 pointing at the promoted DB.
4. Repoint: Cloudflare/geo-DNS `*.solofx.net` API + Studio + Supabase client base URL →
   eu1's API port; update Supavisor/pooler + app `NEXT_PUBLIC_SUPABASE_URL`/keys if needed.
5. Point WAL-G archiving at QNAP MinIO under a `eu1` prefix.
6. Rebuild a new standby (us2/eu2) from the new primary; note old us1 as the new standby.
- [ ] Document failback (reverse) once eu1 is primary and us1 is repaired.

### Phase 5 — Read speed / geo-routing (all)
- [ ] Cloudflare geo-routing to nearest region API (currently all traffic → us1; a single
      DNS record `supabase.solofx.net` → us1 with `proxied` CDN).
- [ ] CDN-cache public **GET** endpoints (catalog, metadata, public storage reads) —
      mirror the Varnish pattern from BUILD_PLAN (cache GETs, pass non-GET/Set-Cookie).
- [ ] Optional future: if per-region read latency matters, add **read-only** replicas +
      a separate read PostgREST per region — but only as a later optimization (not stock,
      adds complexity). Not in scope now.

---

## 5. Definition of Done

- One writable Supabase primary (us1) serving all writes; single API base URL.
- eu1 async standby caught up; failover to eu1 tested end-to-end (DB + full API) ≤ 15 min.
- WAL-G PITR backups flowing to QNAP MinIO daily; **restore tested**.
- us2 observing replication lag + service health (alert on lag > N and on standby loss).
- No single point of failure for data: primary loss → eu1 promotes; primary+eu1 loss →
  PITR restore from QNAP MinIO.

---

## 6. Gotchas / Notes

1. **Supabase ≠ Appwrite at the replication layer.** Clients talk to PostgREST/auth/storage
   over HTTP, all write-coupled to one Postgres. Streaming replicas are **read-only**.
   The Appwrite "local replica + pgpool read/write split" does not carry over.
2. **Replicate via raw Postgres, not Supavisor.** The pooler (`:55432`) is a connection
   pooler and cannot stream WAL. Expose the real `supabase-db` on a separate Tailscale
   port (`55433`) for `pg_basebackup`.
3. **Same image on the standby.** Use `supabase/postgres:17.6.1.136` on eu1 so extensions
   (pgsodium, etc.), roles, and config match — a clean `pg_basebackup` inherits them.
4. **Port conflict on us1:** litellm owns `0.0.0.0:5432`; bind replication to a unique
   port on the Tailscale IP (`100.74.77.39:55433`), never `0.0.0.0`.
5. **Backup target must be off-region** (QNAP MinIO) so losing us1 doesn't lose backups.
   MinIO also runs on us1 but that's same-host — not DR.
6. **Test the restore.** A backup you've never restored is not a backup.
7. **Replica PostgREST schema caches go stale after DDL.** Replicas are read-only, so
   PostgREST can't `LISTEN` on the `pgrst` channel (logs spam "session is read-only") and
   never sees new tables. After creating tables on the primary, **restart
   `supabase-rest-replica`** on ug/eu1/eu2/us2 to refresh their schema caches.
8. **Writes must never hit the read-only replicas.** The `rest` cluster includes us2 for
   read scaling, but it also catches POST/PUT/PATCH/DELETE → random "read-only" errors.
   Fixed with a dedicated `us1_rest` cluster (primary only) + `rest-v1-write` route that
   matches `POST|PUT|PATCH|DELETE /rest/v1/*` **before** the catch-all `rest-v1-protected`
   route. Keep this ordering if you touch the Envoy routes.
9. **us2's read API uses bare paths, not `/rest/v1/`.** us2 nginx proxies `location /`
    (Envoy does the `prefix_rewrite` before it arrives), so hitting `us2:5556/rest/v1/x`
    directly returns `PGRST125`. eu1/eu2/ug strip `/rest/v1/` in nginx. Different convention
    per node — through the Envoy mesh both work identically.
10. **Replica config must match (or exceed) the primary — always.** Postgres requires the
    replica's `max_wal_senders`/`max_replication_slots` to be ≥ the primary's. Raising them
    on us1 **without the replicas crash-loops every replica** (`recovery aborted because of
    insufficient parameter settings`). Change these on **all nodes together** — see
    `scripts/replica-config.sh` (TODO). This bit us during the Aug 2026 outage.
11. **PostgREST doesn't expose newly-created views through the pooler.** A fresh view gets
    `PGRST205` ("not in schema cache") and `NOTIFY pgrst` may not pick it up via Supavisor.
    **Use RPC functions** (they appear after `NOTIFY pgrst, 'reload schema'`) for new read
    objects — see §2.5. After any DDL, restart `supabase-rest` + each replica's
    `supabase-rest-replica`.
12. **WebSockets (Realtime) must be piped through Varnish.** Varnish strips the hop-by-hop
    `Upgrade`/`Connection` headers on `return (pass)`, so realtime websockets return `400`.
    Fix: detect `req.http.Upgrade ~ "(?i)websocket"` → `return (pipe)` in `vcl_recv`, and
    re-add the upgrade headers in a `vcl_pipe` block. Applied to us1's `supabase-varnish`.
13. **A replica that lags past WAL retention needs a full re-clone.** If the primary recycles
    the WAL the replica still needs (`requested WAL segment ... already removed`), streaming
    can't resume — run `pg_basebackup` fresh (§ QNAP re-clone runbook). WAL-G archiving is
    enabled and `max_slot_wal_keep_size` is now **16GB** (512MB silently invalidated slots
    during outages); a replica offline beyond that still needs a re-clone.
14. **Container config bind-mounts can be wiped by a power outage.** QNAP's `varnish-ug`
    S3-cache VCL path became an empty directory after the outage (the read API is nginx
    `supabase-rest-proxy` on `:5556` and is unaffected by that VCL). Keep copies of every
    container config (VCL, nginx, postgres overrides) in the repo (`replica-configs/`) so a
    wipe is a one-command restore.
15. **QuObjects/Swift is open (no auth on GET object reads).** Verified: segments return 200
    with or without tokens/headers. The **only gate is the HMAC token** the worker/Go mesh puts
    on the *playlist*. If you drop per-segment validation, segment paths are effectively public
    once cached at the CF edge. Do not rely on the origin for auth.
16. **Cloudflare worker secrets are write-only.** You cannot read back `SIGN_SECRET` via
    wrangler/API — the dashboard shows it encrypted. To share it with the Go mesh, **rotate**
    it: set a new value on the worker (`wrangler secret put`) and the same value as
    `SFX_SIGN_SECRET` on the Go service. Keep both in sync (see §15).

---

## 7. Smoke Trial (Aug 2026) ✅

End-to-end verification of the full read/write path. Result: **all 6 layers pass**.

| Layer | What was tested | Result |
|---|---|---|
| Schema + RLS | `public.tv_shows` (27 rows) + `public.hero_banners` (3 rows), anon-read RLS policies | ✅ |
| Write path | POST `/rest/v1/*` (service role) → us1 primary | ✅ 201 |
| Replication | Rows visible on ug/eu1/eu2/us2, slots 0 lag | ✅ 27/3 everywhere |
| Per-region reads | Each replica read API (direct tailnet) | ✅ (us2 = bare path) |
| Geo-routing | Spoofed `CF-IPCountry` against Envoy, proved via nginx access logs | ✅ Africa→ug, EU→eu1+eu2, US→us1+us2 |
| CDN cache | anon GET on `edge.solofx.net` | ✅ MISS→HIT |

- Trial data loaded from the Firebase exports (`exports/tv_shows.ndjson`, `hero_banners.ndjson`),
  transformed to snake_case via `jq`, inserted through the public REST API.
- **Bugs found & fixed:** (1) writes round-robining into read-only replicas → `us1_rest`
  cluster + `rest-v1-write` route; (2) stale replica PostgREST schema caches → restart
  required after DDL (see Gotchas #7/#8).
- **Ops improvement:** `access_log /dev/stdout;` added to the 4 replica nginx proxies
  (ug/eu1/eu2/us2) so geo-routed reads are visible in `docker logs`.
- MCP on `/mcp` is **deny-by-default** (see earlier MCP hardening); the IP allow-list was
  reverted because Docker NAT makes every connection appear as the bridge gateway
  (`172.27.0.1`) — allowing it effectively opened MCP to everyone.

---

## 8. Go Functions (api service) ✅

Supabase Edge Functions are **Deno-only**, so "functions in Go" = a Go HTTP microservice
exposed through the same Envoy gateway, mimicking the edge-function contract (same URL
scheme + `apikey`/`Authorization: Bearer <jwt>` auth) so clients don't change.

### Architecture
```
client → edge.solofx.net/api/v1/<name>   (public, via CF + worker)
       → Envoy :8555  route "api-v1-all" (prefix /api/v1/, prefix_rewrite: /) → cluster "api"
       → supabase-api container  (Go 1.25, stdlib only, 17MB, zero deps)
       → PostgREST via mesh  (http://api-gw:8000/rest/v1, service-role key)
```
- Container `supabase-api` runs on the `supabase_default` network on us1; image `salt-gofn`
  built from `/opt/supabase-gofn/` (binary + Dockerfile). Runs **alongside** the Deno
  edge-runtime (`/functions/v1/*` untouched) — zero risk to existing routes.
- Code: `salt-media-migration/supabase-gofn/main.go` (stdlib `net/http`, Go 1.22+ mux,
  catch-all dispatcher that extracts the function name from the last path segment).
- Envoy: cluster `api` in `cds.yaml` (STRICT_DNS → `supabase-api:8080`, health
  `/api/v1/health`); route `api-v1-all` in `lds.template.yaml` (basic_auth disabled,
  RBAC allow_all — auth is app-level). Not in Lua `PROTECTED_ROUTES` → passes through.
- CORS: headers added in Go (and Envoy's own CORS filter covers the public path).

### API contract (two layers)
```
/rest/v1/*   = DATA  — PostgREST: direct table/view access, RLS-guarded, anon/service key.
                        Read-heavy path: CDN-cached + geo-routed to nearest region. Keep public.
/api/v1/*    = LOGIC — Go service: business logic, auth decisions, external integrations.
                        If it needs a decision or touches an external service, it goes here.
```
- **Rule of thumb:** `/rest/v1/` reads/writes your data; `/api/v1/` runs your business.
  Don't rename `/rest/v1/` (Supabase platform standard; the cache + geo-routing depend on it).
- To "hide" the raw data API later: route everything through `/api/v1/` and keep PostgREST
  internal-only — but that forfeits the free CDN+geo read path; do it only if schema exposure
  becomes a real concern.

### Functions implemented
| Function | Route | Auth | What it does |
|---|---|---|---|
| `health` | `GET /api/v1/health` | none | status + live DB ping (tv_shows count via Content-Range) |
| `catalog` | `GET /api/v1/catalog?q=&type=` | anon/service key | search `tv_shows` by title (`ilike`) + type filter via PostgREST |

### Adding a function
1. Add a `case "name": s.handleName(w, r)` in `dispatch` (auth enforced for all but `health`).
2. `GOOS=linux GOARCH=amd64 go build -o salt-gofn-linux .`
3. `scp salt-gofn-linux Edge:/opt/supabase-gofn/` → `docker build` → `docker rm -f supabase-api && docker run -d --name supabase-api --network supabase_default -e PG_REST_URL=http://api-gw:8000/rest/v1 -e SERVICE_ROLE_KEY=... -e ANON_KEY=... salt-gofn`
4. Test via `curl http://127.0.0.1:8555/api/v1/<name>`.

> **TV traffic outbox:** when recreating `supabase-api`, add
> `-v /opt/supabase-gofn/spool:/var/lib/salt-gofn -e OUTBOX_ENABLED=1 -e OUTBOX_PATH=/var/lib/salt-gofn/outbox.db -e OUTBOX_DRAIN=1`
> so TV/radio traffic, content/ad analytics, and Varnish snapshots are buffered
> durably while TimescaleDB is unreachable. Use `OUTBOX_DRAIN=0` for store-only
> during an outage. Recover dead jobs with the service-role endpoint
> `POST /api/v1/replayOutboxDead`. See the repo README.

### Verification (Aug 2026)
- `health` → 200 `db_status:ok`; `catalog?q=Con` → `Connected` (live data).
- No/invalid key → **401**. Public path `edge.solofx.net/api/v1/health` → **200** (CORS OK).
- Test UI: `salt-media-migration/react-app` (Vite) — health check + catalog search
  wired to `/api/v1/*` with the embedded anon key.

### Migration note
Firebase `onCall` functions are the same contract: JSON request → JSON response, auth via
token. Porting to Go means rewriting against the new Postgres schema — the old JS is the
spec. Read-heavy catalog functions often become PostgREST views/RPCs with **no function
at all**; only "logic + DB" and external-integration functions need the Go service.

---

## 9. Observability (Grafana + Prometheus on Linode) ✅

- **grafana VPS** (139.162.162.37, Linode, tailnet `100.98.214.99`) joined the tailnet; 2GB swap added.
- **Prometheus** (docker, `100.98.214.99:9090`) scraping all 5 nodes: `node_exporter` (`:9100`) + `postgres_exporter` (`:9187`) — 10 targets up.
- **Grafana v13** (docker, `100.98.214.99:3000`) replaced the broken native install. Admin set, Prometheus datasource added, imported **Node Exporter Full** (#1860) + **PostgreSQL** (#9628) dashboards.
- **Friendly instance labels**: Prometheus relabels `instance` → `us1/ug/eu1/eu2/us2` (was raw tailnet IPs) so all dashboards read cleanly.
- **Custom dashboard "Supabase Mesh Overview"** (`/d/supabase-mesh/supabase-mesh-overview`): all 5 nodes on one screen — CPU/mem/disk/load/network + Postgres connections/transactions/cache-hit + **replication lag** + primary/replica role, with an instance dropdown.
- Access: `http://100.98.214.99:3000` (tailnet only). Config on grafana VPS: `/opt/monitoring/`.
- Note: old native Grafana (and its Loki datasources) removed. Loki/promtail still run on us1 — re-add a Loki datasource if log dashboards are wanted.
- Suggested alerts to add later: node down, disk > 85%, replication lag, postgres up/down.
- **100% CPU / Server Freeze Fix:** High cardinality cAdvisor metrics across 5 nodes (each running 10-20 containers) overloaded Prometheus TSDB RAM on the small Linode VPS. RAM exhaustion caused aggressive swap thrashing (`2GB swap`), locking CPU at 100% (`iowait`) and freezing SSH/Tailscale.
  - **Fix:** `prometheus.yml` updated with `metric_relabel_configs` to drop raw cgroups and keep only essential container metrics (`container_cpu_usage_seconds_total`, `container_memory_working_set_bytes`, `container_start_time_seconds`, etc.) with cAdvisor `scrape_interval: 30s`.
  - **Deployment:** Copy `monitoring/prometheus.yml` to `/opt/monitoring/prometheus.yml` on the `grafana` VPS and run `docker reload` / `docker restart prometheus` (plus `--storage.tsdb.retention.size=5GB` flag).

---

## 10. Multi-App on the Mesh — Option C (future)

For hosting several products (e.g. Salt Media, PlayItLoud) on the 5-node mesh with
**full isolation**. Each app = its own Supabase project = **its own primary node + its
own read replicas across the mesh**. NOT built yet — this is the forward target once an
app outgrows schema-sharing (Option A).

### Concept
```
app.solofx.net ──► Cloudflare/Envoy ──► app's primary ──► app's replicas
                  (Host-header routing)   (us1|us2|…)      (2× across mesh)
```

### Node assignment (proposal)
| App | Primary | Replicas |
|---|---|---|
| Salt Media (existing) | us1 (live) | ug + eu1 + eu2 + us2 (live) |
| PlayItLoud (new) | us2 | eu1 + eu2 + ug (us1 stays Salt primary) |

- us2 currently runs a Salt **replica**; to become PlayItLoud's primary it must be
  **unsubscribed from Salt** (`pg_drop_replication_slot` on us1), then re-cloned as
  PlayItLoud's primary (or a fresh `pg_basebackup` from a new PlayItLoud primary).
- Each app keeps its own: `postgres` database/primary, Supavisor tenants, Envoy gateway
  port or Host-header route, keys (`JWT_SECRET`, anon/service-role), backup prefix.

### Routing & identity
- **Cloudflare**: one zone (`solofx.net`), one CNAME per app
  (`playitloud.solofx.net` → tunnel/worker); the worker relays to the right origin.
- **Envoy**: either a second gateway port per app OR one gateway keyed by Host header
  (route `virtual_hosts` per app). Go service dispatches per app prefix or Host.
- **No cross-app data**: separate Postgres clusters → physical isolation by default.

### Moving an app from Option A → Option C
1. In the shared project, `pg_dump --schema=<app_schema>` (schema + data) on us1.
2. Stand up the new app's primary on us2 (fresh `supabase/postgres:17.6.1.136`, load dump).
3. Clone replicas (`pg_basebackup`, one slot per standby) from the new primary.
4. Point the app's Envoy route + DNS at the new cluster; update app keys/base URL.
5. Remove the app's schema + RLS from the shared project once traffic is cut over.
   - The schema/RLS work is reusable — no redesign needed.

### Ops implications (per app, multiplied)
- N × WAL-G backup streams (each app → QNAP MinIO under its own prefix).
- N × failover runbooks (promote standby → repoint DNS/keys) — each app independent.
- N × monitoring: Prometheus targets + per-app dashboard filters; Grafana already
  relabels by node, add per-project labels.
- Resource budget per node must cover the apps assigned to it (each app's primary does
  the write work; each replica adds read/CPU).

### When to use this vs Option A
- **Option A (one project, schema-per-app + `app_id` JWT RLS)** — while apps are small,
  learning, or sharing infra cost. Zero extra ops.
- **Option C** — when an app needs hard isolation, independent scaling/upgrades, or its
  own failover guarantees. The migration path is `pg_dump` + re-clone, so A→C is safe.

---

## 11. Analytics — TimescaleDB (self-hosted) ✅

BigQuery replacement for self-reliance. TimescaleDB = Postgres + time-series (hypertables,
`time_bucket`, retention). Runs as a **separate instance**, NOT on the Supabase primary.

### Deployment (on ug/QNAP)
- Container `timescale-db` (`timescale/timescaledb:latest-pg17`, **2.29.2**),
  `--restart unless-stopped`, **x86_64**.
- Data volume: `/share/CACHEDEV1_DATA/timescale/data` (3.2 TB free on the NAS — bulk
  time-series belongs here, not on us1's 129 GB). Creds in
  `/share/CACHEDEV1_DATA/timescale/.env` (`TIMESCALE_PASSWORD`).
- Database `analytics`, extension `timescaledb` enabled.
- Access: tailnet only `100.116.185.70:55439` (also reachable from us1's Go service over
  the tailnet). Password in the `.env` above.
- Sample hypertable: `public.content_views` (content_id, view_time, region, user_id,
  duration_s, ad_impressions) — 182 seeded rows; verified `time_bucket` queries.
- **Note:** ug is a busy NAS (transcode workers, varnish, replica). Fine for an
  idle-until-queried analytics store — just avoid heavy reporting during transcodes.
  If the time-series ever outgrows it, chunk-partition by region or add a dedicated node.

### Why a separate instance (not the primary)
- Analytics workload (aggregates, retention) must not compete with OLTP writes.
- The Supabase `supabase/postgres` image doesn't ship TimescaleDB; a dedicated
  `timescale/timescaledb` image keeps the primary stock/upgradeable.
- It lives on the QNAP because time-series + backup data is bulk — the NAS (3.2 TB free)
  is its natural home, and it stays off the OLTP primaries.

### How it slots into the stack (replaces BigQuery)
- **Writer:** the Go service (`supabase-api`) pushes aggregates → TimescaleDB hypertables
  (via `pgx` or `lib/pq`), replacing the `sync*ToBigQuery` triggers + BigQuery syncs.
- **Reader:** the ~35 analytics functions (revenue, retention, views, payouts, geographic,
  device) read hypertables instead of BigQuery. Report reads are non-critical → fine on ug.
- **Scheduled aggregation:** `pg_cron`/Go workers feed it (the `pollsHourlyAggregation` /
  `refreshCache` pattern already exists).
- **Scaling later:** hypertables can move to eu2 (664GB free disk) or a dedicated node
  when the time-series grows; chunks can be partitioned by region.

### Admin
```sh
ssh nas-ts 'D=/share/CACHEDEV1_DATA/.qpkg/container-station/bin/docker; $D exec -it timescale-db psql -U postgres -d analytics'
# or from a Mac on the tailnet (psql required):
PGPASSWORD=$(cat /tmp/tspw.txt) psql -h 100.116.185.70 -p 55439 -U postgres -d analytics
```

---

## 12. QNAP Outage Post-Mortem (Aug 2026)

**Event:** Power outage at the QNAP (ug). On return, the ug replica crashed and UG reads
failed (503) until cross-region failover was added.

### Timeline & root causes
1. **Replica crash-loop on reboot** — primary had `max_wal_senders=20` but QNAP still had
   `10` (raised on us1 earlier, never propagated). Postgres refuses to start recovery when
   the replica setting is lower than the primary's (Gotcha #10).
2. **WAL purged during the outage** — QNAP was ~8h behind; the primary recycled the WAL
   segments it needed (`requested WAL segment ... already removed`). Streaming couldn't
   resume → required a **full `pg_basebackup` re-clone** (Gotcha #13).
   - Root cause of the purge: **`max_slot_wal_keep_size=512MB`** (a standby offline longer
     than that gets its slot invalidated — `wal_status=lost`). Raised to **16GB**.
3. **QNAP read API down** — REST is nginx (`supabase-rest-proxy`, `:5556`), not
   `varnish-ug`. The `varnish-ug` S3-cache VCL was also wiped (bind-mount emptied);
   both were rebuilt (Gotcha #14).
4. **No failover** — UG geo-routed to `ug_rest` (QNAP only); with QNAP down it 503'd.
   Fixed by adding cascading priorities (§2.6).

### Outcome / fixes applied
- Re-cloned the QNAP Postgres replica (fresh `pg_basebackup` + `qnap_replica_slot`), caught up ≤5s.
- Rebuilt the QNAP `varnish-ug` **S3-cache** VCL on `:5558` (REST is nginx `supabase-rest-proxy` on `:5556`; video varnish `varnish-cache` untouched).
- Bumped `max_wal_senders=20`/`max_replication_slots=10` on all 4 replicas.
- Added cascading cross-region failover in envoy (§2.6); live-verified UG→EU→US.
- App read path moved to `/rest/v1` RPCs (CDN + Varnish + geo) so a region being down
  no longer hammers us1 (§2.5).
- Raised `max_slot_wal_keep_size` **512MB → 16GB** and added `replica-health.timer` on us1
  (5-min checks for lost/inactive slots, lag, archiver failures, disk; see
  `scripts/replica-health.sh`) with optional `ALERT_WEBHOOK_URL`.

### Open TODOs (prevention)
- [ ] **WAL-G backup-push (full base backups)** — continuous WAL archiving is active
      (verified: 44k archived, 0 pending), but scheduled full backups are still deferred.
- [x] `wal_keep_size=8GB` on the primary.
- [x] `max_slot_wal_keep_size=16GB` (was 512MB) — slots no longer invalidate after short outages.
- [x] `replica-health.timer` on us1 — 5-min slot/lag/archiver/disk checks + optional webhook.
- [ ] Commit remaining container configs (QNAP `nginx-rest`, wal-g overrides) to
      `replica-configs/` — see §14.
- [ ] `scripts/replica-config.sh` to apply Postgres settings to all nodes in lockstep.
- [ ] Enable QNAP snapshots on the replica data/config volume for instant rollback.
- [ ] Prometheus alerts (in addition to the systemd timer): replica down / replay lag
      > 5 min / crash-loop.
- [ ] Optional guarded auto-reclone (opt-in; only when slot=lost and replica down > 15 min;
      dry-run mode first).

### QNAP replica re-clone runbook (when WAL is purged)
```sh
# On QNAP: stop + remove the broken replica (data is a read-only copy)
ssh nas-ts 'D=/share/CACHEDEV1_DATA/.qpkg/container-station/bin/docker; \
  $D stop supabase-replica; $D rm supabase-replica'

# Fresh basebackup from us1 primary over the tailnet (replicator creds from primary_conninfo)
ssh nas-ts "D=/share/CACHEDEV1_DATA/.qpkg/container-station/bin/docker; \
  setsid \$D run --rm -v supabase-replica-pgdata:/var/lib/postgresql/data \
  -e PGPASSWORD=<replicator_password> supabase/postgres:17.6.1.136 sh -c \
  'chown -R postgres:postgres /var/lib/postgresql/data && su postgres -c \
  \"pg_basebackup -h 100.74.77.39 -p 55433 -U replicator -D /var/lib/postgresql/data \
  -R -S qnap_replica_slot -X stream -P\"'"  # -R writes standby.signal + primary_conninfo

# Recreate the container (port 55432, config mount, restart unless-stopped)
ssh nas-ts 'D=/share/CACHEDEV1_DATA/.qpkg/container-station/bin/docker; \
  $D run -d --name supabase-replica --restart unless-stopped \
  -v supabase-replica-pgdata:/var/lib/postgresql/data \
  -v /share/CACHEDEV1_DATA/supabase-replica/wal-g.conf:/etc/postgresql-custom/wal-g.conf \
  -p 100.116.185.70:55432:5432 supabase/postgres:17.6.1.136 -c config_file=/etc/postgresql/postgresql.conf'

# Restart PostgREST so its schema cache sees new RPCs (Gotcha #7)
ssh nas-ts 'D=...; $D restart supabase-rest-replica'
```
Verify: `pg_is_in_recovery=t`, replay lag ≤ a few seconds, and the UG geo route returns 200.

### QNAP config-fix workaround (admin-owned files)
Config files under `/share/CACHEDEV1_DATA/...` are owned by `admin`; the ops account
(`solofx`) can't write them and there's no passwordless sudo. Write via a throwaway root
container:
```sh
ssh nas-ts 'D=/share/CACHEDEV1_DATA/.qpkg/container-station/bin/docker; \
  $D run --rm -v /path/to/file:/v/out alpine:3.20 sh -c "cp /tmp/in /v/out"'
```
Prefer fixing ownership (`chown solofx`) so this isn't needed — TODO.

---

## 13. Realtime (Supabase postgres_changes) ✅

See §2.5 for the read path. Realtime specifics:

- **Publication:** `supabase_realtime` contains `epg_programs, epg_stations, tv_shows,
  seasons, episodes, ads, events` (INSERT/UPDATE/DELETE).
- **App side:** `supabase_flutter` + `SupabaseClient` (url from `MESH_API_URL`, anon key).
  `TVRepository`, `RadioRepository`, `OndemandPlaylistsNotifier`, `AdService` each subscribe
  to postgres_changes on their tables and force-refresh on change. Firestore listeners kept
  as a backup path.
- **Self-host caveats:**
  - Realtime needs `max_replication_slots` ≥ realtime's slots (it uses 2 logical slots).
    If it can't create its slot it crash-loops with `ReplicationMaxWalSendersReached`.
  - The realtime websocket must pass through Varnish → `return (pipe)` (Gotcha #12).
  - Supabase client protocol **v2** (`vsn=2.0.0`) is used by default; older self-host
    realtime spoke v1 — if joins time out, check protocol support.

---

## 14. Repo layout for cluster configs (TODO)

Track the per-node config files that were lost during the outage so recovery is a copy:

```
replica-configs/
  ug/
    varnish-ug.default.vcl      # :5558 QuObjects/S3 cache VCL (NOT REST)
    nginx-rest/nginx.conf       # :5556 read API (/rest/v1 -> PostgREST :5555)
    wal-g.conf                  # max_wal_senders=20 etc.
  eu1/ eu2/ us2/ us1/
    wal-g.conf
    envoy/cds.yaml              # canonical (also in supabase docker volumes)
    envoy/lds.template.yaml
```

---

## 15. SFX Video Delivery — signing on the Go mesh, CF edge cache ✅

On-demand video (`objects.solofx.net`, OpenStack Swift / "QuObjects" on QNAP) is served
through a multi-layer cache. Signing was moved from the Cloudflare worker onto the **Go mesh**
(part of the Supabase cluster) to cut worker cost and get geo-latency.

### Chain
```
app → Go mesh (replicas) signSfxUrl → HMAC-signs the master playlist natively (SFX_SIGN_SECRET)
    → player fetches m3u8 from objects.solofx.net (worker accepts the Go token)
    → CF edge caches video segments by path (Cache Rule "sfx-s3-cache", query-string ignored)
    → on CF MISS: fill directly from QuObjects (origin is open — no token required)
    → QuObjects varnish (varnish-cache :8082 on ug) caches segments 24h
```

### Layers verified (live)
| Layer | What it caches | Status |
|---|---|---|
| Cloudflare Cache Rule (`sfx-s3-cache`) | Public objects (posters) 4h; segments 24h | ✅ `cf-cache-status: HIT` (query ignored) |
| QuObjects Varnish (`varnish-cache` :8082, ug) | Video segments `.m4s`/`.ts` 24h | ✅ `X-Cache: VARNISH-HIT` |
| Cloudflare + us1 Varnish | Catalog/EPG RPCs 60s | ✅ `x-cache: HIT` |
| Go mesh | HMAC signing (SFX_SIGN_SECRET) | ✅ native, byte-identical to worker |

### Key facts
- **QuObjects (Swift) is open** — GET object reads require no auth (verified: token/header all return 200).
  The only real gate is the worker's HMAC token check on the playlist.
- **Signing algorithm** (must match the worker exactly):
  `token = base64.RawURLEncoding( HMAC-SHA256(SFX_SIGN_SECRET, "${path}:${exp}") )`, `exp = now + 4h + 300s`.
  Implemented in Go as `sfxHMAC()` in `functions/superbase/ondemand_misc.go`; verified byte-identical.
- **Secrets**: `SFX_SIGN_KEY` (X-Sign-Key header) and `SFX_SIGN_SECRET` (HMAC key) both live in
  the Go service env. The worker's `SIGN_SECRET` was **rotated** to match (Cloudflare secrets are
  write-only — cannot be read back; rotate to set the same value on both).
- **Playlists** (`.m3u8`) are `no-store` / pass-through (they change during transcoding + carry
  per-session tokens). Only **segments** are cached at the edge.

### Cost / bandwidth
- Cloudflare **bandwidth is free** (all plans). The cost driver is **request/worker invocations**.
- Signing on the Go mesh (replicas) removes the worker from the signing path → worker only does
  playlist rewriting (~2-3 req/view) → ~$600+/mo → under $10/mo at 1M MAU.

### Open TODOs (playback repo — separate git)
- [ ] Move **playlist rewriting** to the Go mesh (fetch + rewrite m3u8 so segments point at plain
      CF-cached paths, no per-segment tokens) — currently the worker rewrites segment URIs.
- [ ] Point the app's `sfx_signing.dart` at the Go mesh instead of `objects.solofx.net/_sign`.
- [ ] Decide if per-segment token validation is wanted at all (origin is open; the playlist is the gate).

---

## 16. Security Hardening — us1/Edge (Supabase primary) ✅

Audit (Aug 2026) found the **write primary** was the exposed node: **no firewall**, SSH
**password auth on**, **no fail2ban**, no malware scanner, and Docker publishing 30+ ports
to `0.0.0.0` — including Postgres `5432`, Supabase pooler/Supavisor `55432/6543`, Redis
`6379`, Prometheus `9090`, Portainer `8000/9443/9001`, Loki `3100`, OpenWebUI `3000`, and
Directus (payment CMS admin) `8055`. The other 4 nodes were already correctly firewalled.

> ✅ **A firewall IS active.** It is enforced with **plain `iptables`**, not the `ufw`
> wrapper — `ufw` being "inactive" does not mean no firewall. `iptables` (the actual packet
> filter) has `INPUT policy DROP` + 10 explicit ACCEPT rules, and the `DOCKER-USER` chain has
> 11 DROP rules, all live and persisted via `edge-firewall.service`.
>
> ❗ **Why not `ufw`:** `ufw enable` flushes and rebuilds Docker's `FORWARD` chain, which
> would break **all** container networking on this production primary until Docker restarts.
> So UFW is kept as a config reference only and **never enabled**; the same rules are applied
> directly with `iptables` (zero outage risk).

### 16.1 Network containment ✅

**Plain-language summary of what the firewall does:**

| Traffic | Policy |
|---|---|
| Host itself (host INPUT) | **DENY by default** (`INPUT policy DROP`) — only the rules below are allowed |
| SSH `22`, web `80/443/81` (npm) | ✅ allowed (public) |
| Tailscale mesh `100.64.0.0/10` + `tailscale0` iface + WireGuard UDP `41641` | ✅ allowed (replication, backups, admin, exporters) |
| varnish shield `8556`, varnish video `8081` (from Docker bridge) | ✅ allowed (public + npm→varnish) |
| Docker-published web/streaming/payment ports (Envoy `8555`, owncast `1935/8080`, playitloud `3005/3010`, DRM `3001`, stats `8099`, Directus `8055`) | ✅ public (kept by decision) |
| Postgres `5432`, pooler `55432`, Supavisor `6543`, Redis `6379`, Prometheus `9090`, Portainer `8000/9443/9001`, Loki `3100`, video-downloader `3002` | 🔒 **Tailscale-only** (DOCKER-USER DROP from public) |
| fail2ban banned IPs | 🚫 dropped (`f2b-sshd` chain) |

**Implementation details:**

- **Host `INPUT`** (`/home/customer/host-input-firewall.sh`): default **DROP**. Allows
  loopback + established/related, the **Tailscale `ts-input` hook** (WireGuard UDP 41641 +
  CGNAT — preserved), Tailscale `100.64.0.0/10`, `22/80/443/81`, host-network varnish
  `8556` (public shield), and Docker bridge `172.16.0.0/12 → 8081/8556` (npm→varnish).
- **`DOCKER-USER`** (`/home/customer/docker-user-firewall.sh`): ACCEPT Tailscale `100.64.0.0/10`
  + Docker bridges `172.16.0.0/12` + loopback; then **DROP** public access to the restricted
  containers. Everything else (`RETURN`) stays public.
- **Corrected for Docker DNAT:** Docker rewrites the published→internal port *before*
  `DOCKER-USER` sees the packet (e.g. `55432→5432`, `3000→8080`, `8555→8000`). Rules therefore
  match **container destination IP + internal port**, not the published port — this was the bug
  that initially left OpenWebUI exposed and briefly blocked streaming-web/enovy. Container IPs
  are pinned in the script; **re-run the script if a container is recreated with a new IP.**
- **Persistence:** `edge-firewall.service` (oneshot, `After=docker.service tailscaled.service`)
  re-applies both scripts on boot; `RemainAfterExit=yes`. Also a copy of the pre-change
  iptables state is saved in `/home/customer/iptables-backup-*.rules`.

**Public-keep list (unchanged):** `80/443/81` (npm), `8555` (Envoy API), `8556` (varnish
shield), `1935`/`8080` (owncast), `3005`/`3010` (playitloud web/admin), `3001` (DRM), `8099`
(viewer stats), and `8055` (Directus CMS / payment gateway — kept public by decision).

**Tailscale-only now:** `5432`, `55432`, `6543`, `6379`, `9090`, `3000`, `8000`, `9443`,
`9001`, `3100`, `3002`. Replication, geo reads, and restic backups are **unaffected** — they
all travel over Tailscale (`100.64.0.0/10` accepted) and were verified live: 5 replicas
streaming with 0 lag, geo-routed anon reads 200 (US + spoofed `CF-IPCountry: UG` → ug), restic
snapshots reachable.

### 16.2 SSH + brute-force ✅
- `PasswordAuthentication no`, `MaxAuthTries 3` — set in `sshd_config` **and** the
  cloud-init drop-in `/etc/ssh/sshd_config.d/50-cloud-init.conf` (it overrode the main config).
  Verified: `Permission denied (publickey)` for password attempts; key auth still works.
- **fail2ban** (`/etc/fail2ban/jail.local`): `[sshd]` jail, `maxretry 5 / findtime 10m /
  bantime 10m`, `iptables-multiport`. Banned 4 scanning IPs within the first minutes of
  activation.

### 16.3 Malware scanning ⏳ (deferred)
- ClamAV + rkhunter + Lynis **install aborted** — `apt-get install` hung (killed cleanly,
  `dpkg --configure -a` completed with no errors, apt healthy, nothing half-installed).
  **TODO:** retry the install, then add a weekly scan cron (Sun 02:00) + daily on-demand
  ClamAV of `/media/data` (payment DB) and `restic check` in the backup cron.

### 16.4 Directus / payment layer (deferred by decision)
- Directus `docker-compose.yml` hardcodes `ADMIN_PASSWORD: "d1r3ctu5"` and
  `SECRET: "et45yehrffgdt4jshr"` in plaintext; `api_keys` table stores the Yo! Payments
  password in plaintext. **Not rotated** (user chose "backup only").
- **Directus DB backup is live** (`backup-directus-db.sh`, daily 03:15, separate restic repo
  `edge-directus`): SQLite online-backup → gzip → restic. 2 GB DB → ~148 MB stored; restore
  verified (151,894 `general_collections` rows + 629,068 `directus_activity` rows queryable).
- **TODO:** rotate Directus SECRET/ADMIN_PASSWORD + Yo/MTN keys; investigate IP
  `146.70.186.116` (21k activity events incl. `directus_flows` edits, no recorded login).

### 16.5 Streaming note
- OvenMediaEngine (`ovenmediaengine`, host-network) has been **exited 10 days** —
  `live.solofx.net` → 525. Left as-is by decision; not caused by the firewall (it was down
  before). Live streaming remains an open item outside this hardening scope.

---

## 17. OpenSearch — dedicated search node on the mesh ✅

New cluster node **`srt-node`** (`139.144.77.47`, SSH alias `edge-srt`, Debian 11, 2 cores /
3.8 GB) — repurposed SRT box now doubling as the mesh's **search node**. Tailnet IP
`100.127.244.33`; added via `tailscale up` (srt-node joins the existing tailnet — the new
firewall on us1 already ACCEPTs `100.64.0.0/10`, so no mesh changes needed).

### Node cleanup (memory)
- Was 3.4 GB used / 192 MB free. Root cause: **440 `docker-proxy` processes** spawned by
  `srt_proxy_pro` (402 published UDP ports `20000-20400`) + `restreamer`'s 24/7 ffmpeg.
- Stopped + `--restart=no`: `affectionate_pare` (srt_proxy_pro, 0 connections) and
  `restreamer`. Kept: `NginX` (npm :81/443), `Teradek_Sputnik` (SRT :554), `nimble`,
  portainer. **Result: 3.4 GiB → 788 MiB used (2.8 GiB free).**

### OpenSearch deployment
- **Container** `opensearchproject/opensearch:2.19.0`, `--restart unless-stopped`,
  `discovery.type=single-node`, `OPENSEARCH_JAVA_OPTS=-Xms1g -Xmx1g`.
- **Tailscale-only**: bound `100.127.244.33:9200` (HTTP) + `:9600` (metrics) — **not
  public** (verified blocked from the internet).
- `vm.max_map_count=262144` (persisted in `/etc/sysctl.conf`) — Lucene mmap requirement.
- Data persisted at `/opt/opensearch/data`. Security plugin **enabled** (TLS + auth; initial
  admin password set via `OPENSEARCH_INITIAL_ADMIN_PASSWORD`).
- Verified: cluster GREEN, full-text `match` + **fuzzy** search OK over the tailnet from us1
  and grafana; index/doc create/delete OK. (First search can miss a just-indexed doc until
  the 1s `refresh_interval` — use `?refresh=true` or allow 1s.)

### Indexer reads from REPLICAS — not the primary
A search index is a **derived cache**, so it must NOT depend on the write primary. The
connector reads catalog data from the **geo-routed read replicas** (tailnet, verified live
from srt-node):

| Replica | Endpoint (verified 200) | Path convention |
|---|---|---|
| us2 | `100.82.159.75:5557` | bare path `/tv_shows` |
| eu1 | `100.116.100.32:5557` | `/rest/v1/tv_shows` (nginx strips prefix) |
| eu2 | `100.99.30.100:5557` | `/rest/v1/tv_shows` (nginx strips prefix) |

- **Failover order:** nearest-region replica → any other replica → primary only as last
  resort. Index stays fresh even with the primary down (replicas keep serving reads).
- **Sync:** interval/cron re-index (RPCs on replicas) and/or Supabase Realtime
  `postgres_changes` (publication already exists) for incremental updates.
- **Source tables:** `tv_shows`, `epg_programs`, `events`, `ads`, `users` — Directus content
  (`articles` etc.) comes from the Directus SQLite DB (separate source), not the replicas.

### Sync connector ✅ (Go indexer, `gofn-indexer/`)
- **`salt-gofn-indexer`** — stdlib-only Go binary that reads catalog data from the
  **read replicas** over Tailscale and bulk-loads into OpenSearch. Deployed to srt-node
  (`/opt/opensearch-indexer/`), runs via systemd timer every **10 min** (oneshot, full
  idempotent rebuild per run).
- **Failover verified live:** dead replica first → times out (15 s) → next replica serves.
  Order: us2 (`:5557` bare) → eu1 (`:5557/rest/v1`) → eu2 (`:5557/rest/v1`). Primary is
  deliberately **not** in the list. Replica base URLs must include each node's path
  convention (us2 bare, eu1/eu2 `/rest/v1` nginx-strip).
- **Indexes:** `saltmedia-tv_shows`, `saltmedia-epg_programs`, `saltmedia-events`,
  `saltmedia-ads`, `saltmedia-users` (7,959 docs live: 8 shows, 145 EPG, 1 event, 7,805
  users with names). Users are paginated (1000/page; replicas return HTTP 206 for
  paginated reads, treated as success) and filtered to non-null names.
- **Verified:** full-text `match`, **fuzzy** typo search (`Sportz`→`Sports`), and
  multi-field search (title+description; user name+email) all return correct hits over
  the tailnet.

### App catalog search wired to OpenSearch ✅
- `supabase-api` (Go service, `/api/v1/catalog`) now queries **OpenSearch first** with
  fuzzy multi-field match on `saltmedia-tv_shows`, **falling back to PostgREST `ilike`**
  if OpenSearch is unreachable. Verified both paths:
  - OpenSearch: `q=Sportz` → `Sports` (response `search: opensearch`)
  - Fallback: stopping OpenSearch → same query returns via PostgREST (`search: postgrest`),
    and auto-recovers when OpenSearch returns.
- **App-facing `/rest/v1` search:** `search_catalog` PostgREST RPC (migration
  `008_search_catalog_rpc.sql`) runs on the replicas and is geo-routed/CDN-cached —
  the app calls `GET /rest/v1/rpc/search_catalog?q=...&type=...&limit=&offset=`. Uses
  pg_trgm similarity ranking over `tv_shows` (title/description). Verified 200 through
  `edge.solofx.net/rest/v1/rpc/search_catalog` for all geo regions.
- **Admin user search** (`/api/v1`): `getUsersPaginated` (and `searchUsers`) in the Go
  service back the admin dashboard's user-management page via OpenSearch `saltmedia-users`.
  Response shape matches the dashboard's `GetUsersPaginatedResponse`. Search ~0.13s,
  fuzzy typo tolerant (`masara`→`masera`/`Masaba Ronald`). No-search lists page via
  PostgREST. The dashboard needed **no frontend changes** (its `/api/users` route already
  proxies to `getUsersPaginated`, which previously 404'd).
- **Varnish search caching** ✅: the us1 origin shield (`supabase-varnish` on :8556,
  VCL `/home/customer/varnish/supabase-shield.vcl`) now caches **search responses** so
  repeated queries don't hit the Go service/OpenSearch:
  - `/api/v1/getUsersPaginated` + `/api/v1/searchUsers` → `X-Cache-Rule=search`, **10s TTL**
    (URL keyed: searchTerm/page/limit are in the query string; response is admin-shared,
    not per-user).
  - `/rest/v1/rpc/search_catalog` (app) already cached as anon `/rest/v1/*` read (60s).
  - Verified through `edge.solofx.net` (tunnel → :8556 shield): admin search and app
    `search_catalog` both MISS → HIT. Reload = `docker restart supabase-varnish`;
    pre-change VCL backed up as `supabase-shield.vcl.bak.<date>`.
- Enabled via `OPENSEARCH_URL` / `OPENSEARCH_USER` / `OPENSEARCH_PASSWORD` /
  `OPENSEARCH_INSECURE` env on the `supabase-api` container (recreated with
  `salt-gofn:new`).
- **OpenSearch credentials:** production uses the **`appsearch`** internal user
  (password generated + rotated at setup) scoped to role `saltmedia_search`
  (index pattern `saltmedia-*` only — verified 403 on system indices). The default
  `admin` user is reserved and kept as break-glass; the demo password from first boot
  is superseded — **do not re-use `OPENSEARCH_INITIAL_ADMIN_PASSWORD` in app config**.
- Build/deploy: `gofn-indexer/README.md` (env vars + examples).

### Joomla articles indexed + Joomla API proxied through the mesh ✅
- **Indexer source:** a small PHP exporter on the Joomla host (`/sfx-articles-export.php`,
  queries the local MySQL, returns published `state=1` articles as JSON, protected by an
  `X-Export-Key` header). The indexer pulls it **directly from the origin IP**
  (`https://65.181.111.128` + `Host: saltmedia.ug`) every 10 min, bypassing Cloudflare.
  5,122 published articles → `saltmedia-joomla_articles` index (title, body(stripped
  HTML), category, created, publish_up, featured, state, hits, created_by, author_name,
  images, etc.). Used for **fast catalog search** (`searchArticles`).
- **Dashboard/app article CRUD via the Joomla API** (`gofn/joomla.go`): the Go mesh
  (`supabase-api` on Edge) proxies the six dashboard functions to the **Joomla REST API**
  (`JOOMLA_API_URL`, Basic auth `saltapi`) — `getNewsArticles`, `getNewsArticle`,
  `createJoomlaArticle`, `updateJoomlaArticle`, `deleteJoomlaArticle`,
  `getJoomlaReference` (categories/authors/tags). This is the same path the origin access
  logs show working (Go-http-client from Edge, 200s). JSON:API passthrough, so the
  dashboard parses exactly what Joomla returns (titles, thumbnails, authors, state, hits).
- **Why the mesh (not direct-from-dashboard):** Cloudflare challenges Basic-auth requests
  to `/api/index.php/v1/` from arbitrary external IPs, but **Edge's** requests pass
  (trusted origin of traffic + Go-http-client UA). The dashboard's Next.js routes proxy to
  the mesh, which calls Joomla from Edge — reliable. The dashboard routes needed **no
  changes** (they already proxy to these mesh functions from commit `be2918e`).
- **Client details:** `joomlaClient` forces **IPv4** (`tcp4`) because the container DNS
  resolves `saltmedia.ug` to an IPv6 AAAA that hangs on the Docker bridge. `JOOMLA_API_URL`
  already includes `/api/index.php/v1` (paths appended directly).
- **Cloudflare note:** `browser_check` restored to **on**; the only WAF custom rule is the
  export-path block (`/sfx-articles-export.php`, 403 for non-`139.144.77.47`) as
  defense-in-depth. The mesh→Joomla API path works with browser_check on (verified).
- **Verified through `edge.solofx.net`:** articles list (state/hits/author/thumbnails),
  single article, categories (21), authors (33) all return correct Joomla JSON:API.

### News dashboard search = OpenSearch (fuzzy), indexed via the Joomla API ✅
- **Indexer pulls from the Joomla API (not a MySQL export)** for consistency: the indexer
  calls the mesh `getNewsArticles` endpoint (which proxies the Joomla API from Edge) in
  pages of 500 → `saltmedia-joomla_articles`. Single source of truth = the same API the
  dashboard reads/writes. 2,024 API-visible published articles indexed (matches the
  dashboard exactly; the API exposes fewer than the raw 5,122 DB rows due to its own
  filtering).
- **Search wiring:** `getNewsArticles?search=X` now queries **OpenSearch first** (fuzzy
  multi-field on title/body, optional category filter), mapping results back to the
  JSON:API shape the dashboard parses (titles, thumbnails, state, hits, category).
  **Falls back to the Joomla API** if OpenSearch is unavailable (verified live).
  List/pagination (no search term) still proxies the Joomla API unchanged.
- **Verified:** typo `sironk` → finds "Sironko Leaders…", `tooro` → 3 results with
  thumbnails, ~1.0-1.5s (faster than the ~3s Joomla API search), fallback works when
  OpenSearch is stopped. No dashboard code change needed (it calls `getNewsArticles?search=`).
- Indexer config: `MESH_BASE_URL` + `MESH_SERVICE_KEY` (replaces the old export-endpoint
  env). The PHP export endpoint (`/sfx-articles-export.php`) is retained but no longer used
  by the indexer; its CF block rule remains harmless.

### Open TODOs
- [ ] RBAC: scoped roles per index (`saltmedia_*` etc.) instead of admin account; rotate the
      initial admin password.
- [ ] Optional: Supabase Realtime `postgres_changes` incremental updates (the 10-min full
      rebuild is sufficient today).
- [ ] OpenSearch-Dashboards for attack-log analysis (§16.4 forensics) — bind tailnet-only.
- [ ] Decide: keep on this box (SRT co-tenant) vs move to a dedicated 8 GB VPS if search
      volume grows.

---

## 18. Joomla site — login lockdown + Cloudflare cache fix (saltmedia.ug) ✅

Debugging a frontend login failure (`/en/component/users/?task=user.login` redirect loop)
uncovered two separate root causes on the **Joomla site** (cPanel host `65.181.111.128`,
separate from the Supabase mesh):

### 18.1 Root cause 1 — Cloudflare was caching the login page
- The zone had a **site-wide cache rule** (`edge_ttl override_origin`, 86400s / 24h) that
  cached **all** Joomla pages, including `/component/users/` (login). A cached login page
  carries **no session cookie**, so the form CSRF token could never validate → login always
  failed (and a GET to `task=user.login` 303-looped).
- **Fix:** removed the aggressive site-cache rule; added a **login bypass** cache rule
  (`cache: false` for `/component/users/`, `/login`, `/edit/`) and a **static-asset cache**
  rule (JS/CSS/images/fonts → `override_origin`, 86400s). Pages now `respect_origin`
  (Joomla sends `no-store`, so they're not edge-cached; login is never cached).
- Also added `.htaccess` `Cache-Control: no-store` for login paths (belt-and-suspenders).
- **Still-open edge limitation:** Cloudflare **strips `Set-Cookie`** for `/component/users/`
  even with `cache: false` on this zone's Free plan (`cache_level: aggressive` not settable
  via API). Frontend login remains impractical through CF; **use the admin backend** for
  editing SP Page Builder pages. Fixing fully needs the dashboard cache_level change or a
  paid plan.

### 18.2 Root cause 2 — password auth was wide open / then too locked
- After earlier hardening, core `plg_authentication_joomla` (password for everyone) was
  **disabled** and a custom **`plg_authentication_soloonly`** plugin (only user `solo`,
  id 438) handled password auth. During debugging the core plugin was re-enabled (open),
  then **re-locked** to `soloonly`-only (verified: solo logs in, `saltapi` rejected).
- **Current auth state:** `joomla=0` (core password off), `soloonly=1` (solo-only password),
  `cookie=1`, WebAuthn passkey enabled. Solo has re-added MFA (TOTP) and changed password.
- **Plugin files** on the host: `plugins/authentication/soloonly/{soloonly.xml, src/, services/}`
  (extension_id 393). TOTP/MFA tables: `#__user_mfa`, `#__user_profiles`.

### 18.3 Operational notes
- **Editing SPP pages:** use the **admin backend** (`/administrator/` → Components → SP
  Page Builder). The frontend `/en/edit/6.html` editor requires frontend auth, which is
  blocked by the CF Set-Cookie limitation above.
- **Frontend login** for visitors is broken by the CF cookie limitation; admin login is fine.
- Cache rules live in zone `http_request_cache_settings` (order: login-bypass → static-assets
  → respect-origin default). Managed via the same CF API token used for the saltmedia.ug zone.

---

## 19. Chat Push Notifications Pipeline & Admin Alert Fix (Sept 2026) ✅

Full end-to-end investigation and resolution of chat push notification failures for admin accounts (`solog80@gmail.com`):

### 19.1 Root Cause & Resolution Summary
- **Firebase Cloud Functions (`salt-media-app1`)**:
  - Fixed a `ReferenceError: Cannot access 'programName' before initialization` TDZ runtime exception in `sendChatNotifications` / `sendTVChatNotifications` ([chatNotifications.js](file:///Users/solomacbookair/Documents/myApps/saltmedia/functions/src/chatNotifications.js)).
  - Updated admin user query to fetch both `isAdmin == true` AND `role == 'admin'` in Firestore.
  - Allowed notification dispatch when an admin posts a message (notifying all non-sending admins and room participants).
  - Categorized push payloads into `mention`, `admin_alert`, and `chat_message` sent via `admin.messaging().sendEachForMulticast()` with proper category titles.
  - Successfully deployed to `salt-media-app1` via `firebase deploy`.

- **Go Mesh Backend Service (`superbase-cluster/gofn`)**:
  - Removed `!body.IsAdminMessage` from notification bypass in [chat.go](file:///Users/solomacbookair/Documents/myApps/superbase-cluster/gofn/chat.go#L413) so admin messages trigger notifications to other admins and room participants.
  - Added dual lookup for `is_admin=eq.true` and `role=eq.admin` when querying admin user records from Supabase REST.
  - Cross-compiled `salt-gofn` (Linux amd64), updated `/app/salt-gofn` in `/supabase-api` Docker container on Edge (`198.204.224.170`), and restarted container (verified `Up` and healthy).

---

## 20. Dart BFF (Backend-For-Frontend) Gateway & SDUI Architecture (Sept 2026) ✅

Full design, implementation, and deployment of the **Dart BFF Gateway** (`saltmedia-bff`) on the **us1 (Edge)** node.

### 20.1 Overview & Workload Split
- **Go Mesh Services**: Retains exclusive responsibility for high-performance media operations (WebRTC, HLS video chunking, DB streaming over Tailscale `100.74.77.39`).
- **Dart BFF (`saltmedia-bff`)**: Serves as the API gateway for the Flutter app (`saltmedia`), aggregating data, validating MTN MoMo subscriptions, and delivering Server-Driven UI (SDUI) layout responses.
- **Shared Package (`saltmedia_shared`)**: Pure Dart package (`MediaItem`, `UIComponent`, `HomeLayoutResponse`) shared by both Flutter app and Dart BFF for 100% compile-time type safety.

### 20.2 Envoy Routing & Cluster Setup (Nov 2026)
- **BFF clusters on Edge Envoy** (`cds.yaml`):
  - `dart_bff`: US local → EU → UG failover.
  - `eu1_bff`: EU local → UG → US failover.
  - `ug_bff`: UG local → EU → US failover.
  - All use `http_health_check: /healthz`.
- **Envoy routes** (`lds.template.yaml`):
  - `GET/HEAD /api/v1/bff/*` is selected by `cf-ipcountry`: EU countries → `eu1_bff`, African countries → `ug_bff`, everyone else → `dart_bff` (US).
  - `GET/HEAD /tv` and `/tv-login` use the same country selection.
  - All other BFF methods (including device-auth POSTs and purge-cache) fall through to `dart_bff` on US, so stateful operations stay on the primary session store.
  - All BFF routes bypass basic auth via `typed_per_filter_config`.
- **Important boundary**: the front door is still the US Edge tunnel. Geo-routed requests travel Edge → EU/UG BFF over Tailscale; this reduces US backend/mesh load and keeps reads regional, but it is not a direct Cloudflare-to-EU/UG front door.

```yaml
- "@type": type.googleapis.com/envoy.config.cluster.v3.Cluster
  name: dart_bff
  type: STRICT_DNS
  lb_policy: ROUND_ROBIN
  load_assignment:
    endpoints:
      - priority: 0   # us1 saltmedia-bff:8080
      - priority: 1   # eu1 100.116.100.32:8088
      - priority: 2   # ug  100.116.185.70:8088
  health_checks:
    - http_health_check: { path: "/healthz" }
```

### 20.3 Live Verification & Response Metrics
- **Public Endpoint**: `https://edge.solofx.net/api/v1/bff/layout/home`
- **HTTP Status**: `200 OK` (`x-envoy-upstream-service-time: 2ms`)
- **Configured Production Streams**:
  - **Salt TV Channel 1**: `https://stream.salttelevision.com/app/stream/abr.m3u8`
  - **Salt TV Channel 2**: `https://stream.salttelevision.com/app/stream2/abr.m3u8`
  - **107 Salt FM**: `https://edge.solofx.net/radio/saltfm.mp3`

### 20.4 Legacy App Compatibility & Fallback Matrix
- **Legacy Apps (v3.1 & older)**: Continue making direct calls to Firebase Firestore / Remote Config & Supabase `/rest/v1` without disruption.
- **Updated Apps (v3.2+)**: Use 3-tier fallback matrix:
  1. **Tier 1**: Call Dart BFF Gateway (`/api/v1/bff/layout/home`).
  2. **Tier 2**: Direct Firebase Firestore layout call if BFF is unreachable.
  3. **Tier 3**: Static local fallback layout (`lib/services/fallback_layout.dart`) if offline.

### 20.5 Multi-Region Replica Expansion (`eu1`, `eu2`, `us2`, `ug`) ✅
- **Base deployment**: `saltmedia-bff` runs on `us1` (US East primary), `eu1` (Europe), and `ug` (QNAP Kampala).
- **Nov 14 2026 rollout**: EU and UG were upgraded to the current `saltmedia-bff:cluster-20261114` image and now use their local PostgREST RPC endpoints:
  - EU: `http://127.0.0.1:5556/rest/v1`
  - UG: `http://100.116.185.70:5556/rest/v1`
- Both nodes now return the full catalog (`~77 KB`, 7 shows, seasons/episodes included), matching US. Previously they returned `~17–19 KB` and missing seasons.
- Edge Envoy geo-routes **BFF GET/HEAD** reads by `CF-IPCountry`; writes and TV device-auth POSTs remain US-only. Shared Upstash session storage is **not yet enabled**.

### 20.6 Automated BFF image rollout (Nov 2026) ✅
- **CI build**: `.github/workflows/bff-image.yml` builds on pushes touching `packages/saltmedia_bff/**` or `packages/saltmedia_shared/**` on `main` / `backup-play-pause-fix`, and via `workflow_dispatch`.
- **Private registry**: `ghcr.io/solog80/saltmedia-bff:latest` plus `sha-<short>` tags. The package is private; GitHub Actions pushes with `GITHUB_TOKEN`.
- **Watchtower**: `containrrr/watchtower:1.7.1` runs on Edge, EU, and UG with `--label-enable --interval 60 --cleanup`. Only containers labeled `com.centurylinklabs.watchtower.enable=true` are touched.
- **Pull auth**: classic GitHub PAT with only `read:packages`, stored in node-local `watchtower.env` files (`chmod 600`), never in the repo.
- **Edge exception**: Edge Docker 29 requires `DOCKER_API_VERSION=1.44` for Watchtower.
- **Verified rollout**: a `workflow_dispatch` rebuild produced image `eddbdfb04214`; Edge, EU, and UG all pulled and recreated BFF within ~60s. All three returned `200` and the full `77 KB` catalog afterward.

### 20.7 Envoy CDS/LDS auto-reload ✅ (Nov 14 2026)
- **Problem**: `path_config_source` was not watching config changes; LDS was generated only at container startup.
- **Envoy config**: both `cds_config` and `lds_config` now use `watched_directory: /etc/envoy`.
- **CDS**: Envoy reads `/etc/envoy/cds.active.yaml`. The entrypoint copies bind-mounted `cds.yaml` to `cds.active.yaml` atomically (`tmp` + `mv`).
- **LDS**: the entrypoint renders `lds.template.yaml` → `lds.yaml` atomically.
- **Watcher**: a 2-second checksum loop regenerates the active CDS/LDS file when the host sources change. Envoy then reloads clusters/listeners in place.
- **Verified**: temporary LDS timeout change and CDS `dns_refresh_rate` change both reloaded without restarting the container; sources were reverted afterward.
- **Backups**: `envoy.yaml.bak.20261114-autoreload`, `docker-entrypoint.sh.bak.20261114-autoreload`, `envoy.yaml.bak.20261114-active-cds`, `docker-entrypoint.sh.bak.20261114-active-cds`.
- **Rule**: edit host `cds.yaml` / `lds.template.yaml`; never edit generated `cds.active.yaml` or `lds.yaml` inside the container.

### 20.8 Automation roadmap (recommended)
| Priority | Automation | Trigger | Validation / rollback |
|---|---|---|---|
| **P0 (next)** | **Envoy config sync** | Push touching `replica-configs/us1/envoy-*` | Parse YAML, copy to host via atomic rename, expect `lds: add/update listener` / `cds: add/update cluster`; rollback from the timestamped `.bak` file. |
| **P1** | **Supabase migrations + PostgREST reload** | Merge touching SQL migrations | Apply on primary, then `NOTIFY pgrst, 'reload schema'`; restart replica PostgREST after DDL. Roll back with a down migration; never auto-run destructive SQL. |
| **P1** | **Post-deploy smoke tests** | After every BFF, Envoy, or Supabase deploy | Check `/healthz`, BFF catalog, `/tv-login`, and Envoy cluster health. Alert/fail closed on non-200 or missing seasons. |
| **P2** | **Varnish VCL** | VCL source change | Validate with `varnishd -C`; reload with `varnishadm vcl.load` / `vcl.use`; keep the previous VCL label for instant rollback. |
| **P2** | **BFF env/secrets rollout** | Secret or env change | Render node env files atomically, restart BFF rolling, verify catalog, keep the previous env file. No secrets in git. |
| **P2** | **Cloudflare DNS/tunnel** | Terraform/API change | Run plan/dry-run, verify `edge.solofx.net` and future `ug-edge` routing; roll back previous DNS/tunnel config. Keep tunnel tokens out of the repo. |
| **P3** | **App release** | Tag or manual dispatch | Build/sign AAB, upload to Play internal track, then promote manually after smoke tests. |

**Keep manual:**
- Postgres promotion/failover and failback.
- WAL-G restore/PITR.
- Destructive or irreversible migrations.
- Cloudflare tunnel token rotation.
- Any change that cannot be validated before applying.

---

## 21. Multi-Region Replica BFF Architecture & Geographic Request Flow (Sep 2026) ✅

### 21.1 Deployed Multi-Region Replica BFF Topology

| Node / Region | Host / IP | BFF Port | Catalog/RPC Backend | Health | Selection |
|---|---|---|---|---|---|
| **us1 (Primary)** | `Edge` (`100.74.77.39`) | `saltmedia-bff:8080` | `http://supabase-rest:3000` | ✅ `200` | Default / non-GET |
| **eu1 (Europe)** | `origin-contabo` (`100.116.100.32`) | `:8088` | `http://127.0.0.1:5556/rest/v1` | ✅ `200` | EU `cf-ipcountry` |
| **ug (Africa)** | `nas-ts` QNAP (`100.116.185.70`) | `:8088` | `http://100.116.185.70:5556/rest/v1` | ✅ `200` | African `cf-ipcountry` |

Verified Nov 14 2026: `CF-IPCountry: DE` served by EU, `UG` served by UG, default served by US; all returned 7 shows with seasons. TV-login GETs geo-route; auth POSTs remained on US.

### 21.2 Envoy Cascading Priority Configuration (`replica-configs/us1/envoy-cds.yaml`)
Envoy uses three clusters with `/healthz` checks:
- `dart_bff`: US → EU → UG
- `eu1_bff`: EU → UG → US
- `ug_bff`: UG → EU → US

`GET/HEAD /api/v1/bff/*` and `/tv*` select a cluster using `cf-ipcountry`; all other methods use `dart_bff` (US). The US `dart_bff` example:
```yaml
  - '@type': type.googleapis.com/envoy.config.cluster.v3.Cluster
    name: dart_bff
    connect_timeout: 4s
    type: STRICT_DNS
    dns_refresh_rate: 5s
    lb_policy: ROUND_ROBIN
    load_assignment:
      cluster_name: dart_bff
      endpoints:
        - priority: 0
          lb_endpoints:
            - endpoint:
                address:
                  socket_address:
                    address: saltmedia-bff
                    port_value: 8080
        - priority: 1
          lb_endpoints:
            - endpoint:
                address:
                  socket_address:
                    address: 100.116.100.32
                    port_value: 8088
        - priority: 2
          lb_endpoints:
            - endpoint:
                address:
                  socket_address:
                    address: 100.116.185.70
                    port_value: 8088
```

### 21.3 Server-Side RAM Caching & Realtime Invalidation
- **30-Second Server RAM Cache**: `saltmedia-bff` maintains an in-memory catalog cache (`catalogMemoryTtl = Duration(seconds: 30)`), serving repeat calls in **4ms** (`x-envoy-upstream-service-time: 4`).
- **Instant Realtime Cache Invalidation**: `POST /api/v1/bff/ondemand/purge-cache` resets the RAM cache (`cachedCatalogResponse = null`). When Supabase Realtime emits `tv_shows`, `seasons`, or `episodes` postgres_changes, the app / backend fires `/purge-cache` to immediately purge stale memory.

### 21.4 End-to-End Request Journey for a User in Uganda
1. **Cold Start**: App displays Hive cache (`ondemand:published_v2`) in **0ms**.
2. **Network Request**: App calls `GET /api/v1/bff/ondemand/catalog` (Cloudflare attaches `CF-IPCountry: UG`).
3. **Cloudflare Edge CDN**: Serves cached response in **~10ms** if Edge hit.
4. **Envoy Geo-Routing**: On CDN miss, Envoy routes GET/HEAD to `ug_bff` (`100.116.185.70:8088` on QNAP Kampala) over Tailscale. The UG BFF reads its local PostgREST RPC (`http://100.116.185.70:5556/rest/v1`).
5. **Stateful path**: TV device login (`POST .../auth/device/start`, `/poll`, `/approve`) and BFF writes stay on US `dart_bff` because sessions are still in-memory; shared Redis is not configured.
6. **Failover**: If the UG BFF fails health checks, `ug_bff` priority moves to EU, then US.

### 21.5 Current limits / next step
- Catalog/EPG/banner GETs are regionally served and reduce US mesh/Redis usage.
- Front-door latency still includes Cloudflare → US Edge → regional BFF. Measured from Uganda: Cloudflare cache HIT ≈50ms, cross-region catalog miss ≈1.1s; US BFF direct from Edge ≈10ms.
- A true direct UG front door would require a working public UG BFF hostname/tunnel route. `ug-edge.solofx.net` currently lands on Supabase Studio Basic Auth, not the BFF.
- For geo-routed device auth or multi-region BFF writes, enable a shared Upstash Redis token on all three BFFs (or sticky routing) before routing non-GET BFF traffic by country.

---

## 22. Varnish Live Concurrent Viewer Analytics Architecture (Sep 2026) ✅

### 22.1 Executive Overview & Architecture
Live TV statistics in `saltmedia-admin-app` are powered by the **Varnish 30-Second Sliding Window Aggregator** in the Go Mesh API (`salt-gofn` in `superbase-cluster`). This replaces legacy BigQuery raw table scans ($0 GCP cost) and fluctuating OvenMediaEngine REST socket snapshots with microsecond-level in-memory accuracy.

```
User Devices (Web / Mobile / SmartTV) ──► Cloudflare CDN (Attaches CF-Connecting-IP)
                                              │
                                              ▼
                                   Varnish Cache Proxy (varnish:7)
                                              │ (varnishncsa stream)
                                              ▼
                                   Host Log Shipper (varnish-log-shipper.service)
                                              │ (UDP :8092)
                                              ▼
                                   Go Mesh API (salt-gofn inside supabase-api)
                                              │ (30s sync.Map Window)
                                              ▼
                                   Next.js Admin Proxy (/api/live-tv-stats)
                                              │
                                              ▼
                                   Admin Dashboard (/analytics/live-tv)
```

### 22.2 Key Technical Capabilities
1. **1:1 Real Device Accuracy**: Filters out duplicate HTTP segment/playlist downloads from the same device (1 device = 1 viewer count over a 30s window).
2. **100% CGNAT & Office Wi-Fi Immunity**: Combines real client IP (`CF-Connecting-IP`) with OvenMediaEngine's unique `session=` token:
   $$\text{Session Key} = \text{CF-Connecting-IP} + \text{"_"} + \text{session=}$$
   Multiple devices sharing a single office Wi-Fi or CGNAT IP are accurately counted as distinct individual viewers.
3. **$0.00 Infrastructure Fee**: Processes Varnish access log streams directly in Go RAM and local TimescaleDB, completely eliminating BigQuery per-query scan fees ($5/TB) and Redis dependencies.
4. **Sub-10 Millisecond Response Latency**: Delivers instant responses for all live TV stats queries.

### 22.3 Endpoints & Performance Summary

| Analytics Feature | Endpoint Path | Source Engine / Storage | Performance & Accuracy |
|---|---|---|---|
| **Live TV Stats** | `GET /api/v1/getLiveTvStats` | Varnish 30s Window (`UDP:8092`) + OME Egress | Sub-2ms, 1:1 real-time concurrent viewers per channel |
| **Viewer Peak** | `GET /api/v1/getViewerPeak` | Varnish 30s Dynamic Peak (`currentVal`) | Sub-2ms, 0% BigQuery cost, 0 hardcoded fallbacks |
| **Viewer Countries & ISPs** | `GET /api/v1/getViewerCountries` | TimescaleDB `public.viewer_daily` + ISO 2-letter mapping | Sub-3ms, ISO 2-letter codes (`UG`, `SA`, `US`, etc.) |
| **Viewer Stats Series** | `GET /api/v1/getViewerStats` | Varnish 30s Window per-stream breakdown | Sub-2ms response time |

### 22.4 Frontend Integration & Flag Rendering
- **Stream Name Normalization**: Maps `stream` and `app/stream` to **Salt TV One**; `stream2` and `app/stream2` to **Salt TV Two**.
- **ISO 2-Letter Country Flags**: `getFlagEmoji(code)` renders native flag emojis (e.g., 🇺🇬 Uganda, 🇸🇦 Saudi Arabia, 🇦🇪 UAE, 🇺🇸 USA) alongside country names.
- **Card Alignment**: Filters out duplicate path alias keys to keep the primary Live Viewers StatCard perfectly aligned with the Live Streams breakdown.

---

## 23. StationPlaylist FM Traffic & Advertiser Ingestion Pipeline (Oct 2026) ✅

### 23.1 Executive Overview & Architecture
Automates commercial spot reconciliation and client billing affidavits for **Salt FM (307)**. Replaces daily manual Excel log extraction from the playout PC (`AIR-PC`) with automated real-time ingestion into TimescaleDB on QNAP (`ug` / `nas-ts`).

```text
[StationPlaylist Studio @ Playout PC (AIR-PC)]
        │
        ├─ Flushes daily CSV: C:\StationPlaylist\Logs\SLog-YYMMDD.csv
        │
[StationPlaylist Traffic Agent] (myApps/stationplaylist-agent-windows)
        │
        ├─ Tails active log in real-time
        ├─ Filters commercial spots (e.g. F:\Adverts\...)
        ├─ In-flight client resolution (MTN, Minute Maid, Airtel, Plascon, etc.)
        ├─ Local state watermark (.spl_agent_state.json) survives power/net cuts
        │
        ▼ HTTPS POST /api/v1/ingestTrafficLogs
  Salt Mesh API (edge.solofx.net)
        ▼ Tailscale (100.116.185.70:55439)
  TimescaleDB on QNAP (analytics DB)
        │
        ├── public.radio_spot_logs (hypertable on played_at)
        ├── public.traffic_client_rules
        │
        ▼ Traffic Officer Pull / Billing
  GET /api/v1/getTrafficAdvertisers
  GET /api/v1/getTrafficAffidavit?client=MTN&format=csv
```

### 23.2 Components & Implementation
1. **TimescaleDB on QNAP (`ug` node, `100.116.185.70:55439`, db: `analytics`)**:
   - Migration: `migrations/tsdb_009_stationplaylist_traffic.sql` (deployed).
   - Hypertable: `public.radio_spot_logs` partitioned on `played_at`.
   - Deduplication: Unique index on `(played_at, log_hash)` guarantees zero duplicate records even if logs are re-scanned.
   - Client Mapping: `public.traffic_client_rules` allows managing client alias regex patterns directly from Postgres without redeploying code.
   - Functions: `get_traffic_advertiser_summary`, `get_traffic_affidavit`, `get_traffic_clients`, `resolve_traffic_client`.

2. **Go Mesh Service (`salt-gofn` inside `supabase-api` on `Edge`)**:
   - Source: `gofn/traffic.go` (deployed to Edge).
   - High-speed multi-row bulk batching (`insertTrafficRecords`) executing over Tailscale in <500ms.
   - Endpoints:
     - `POST /api/v1/ingestTrafficLogs`: JSON batch ingestion from Windows Agent.
     - `GET/POST /api/v1/stationPlaylistWebhook`: Native Studio Now Playing HTTP stream.
     - `POST /api/v1/uploadTrafficLogFile`: Multi-part CSV file upload.
     - `GET /api/v1/getTrafficAdvertisers`: Summary query for dashboard.
     - `GET /api/v1/getTrafficAffidavit`: Certified Proof of Performance with CSV download (`?format=csv`).

3. **Playout PC Agent (`myApps/stationplaylist-agent-windows`)**:
   - Standalone Go binary: `dist/StationPlaylistTrafficAgent.exe` (Windows x64).
   - Pre-built distribution zip: `StationPlaylist.TrafficAgent-win-x64.zip`.
   - Zero-install fallback: `scripts/StationPlaylist-TrafficSync.ps1` for Task Scheduler.
   - Verified live: Ingested 120 advert plays from `SLog-261014.csv` with 100% accuracy.

---

## 24. Payments — Yo! → TimescaleDB + email receipts (Nov 2026)

The new app pays through the **Dart BFF** (no API key in the client) → **Go mesh**
→ Yo!. The mesh writes one payment ledger to **TimescaleDB**, which is the
dashboard's source for up-to-1-year queries. Supabase Postgres holds only the
ephemeral rate-limit counters; **no Upstash** and **no Directus** on this path.

### Data flow

```text
New app ──► BFF /api/v1/bff/payments/yo/{initiate,status}   (keyless)
                 ▼
          Go mesh (service key)
            ├─ rate limit: Supabase public.rate_limits + check_rate_limit()
            ├─ Yo! API (acdepositfunds / actransactioncheckstatus)
            ├─ analytics.payments (Timescale hypertable)          ← dashboard
            ├─ payment.upsert outbox when Timescale is down
            └─ email receipt poller ──► SMTP + system_emails

Legacy app ──► Firebase initiate/check (unchanged IPN/failure URLs)
Yo IPN/failure ──► Firebase yoWebhooks ──► POST /api/v1/recordYoPayment ──► Timescale
  (mesh POST /api/v1/yoIpn and /api/v1/yoFailure are ready for the future cutover)

Admin dashboard ──► GET /api/v1/getPaymentMetrics ──► Timescale
```

### Migrations
- `migrations/tsdb_017_payments.sql` — `analytics.payments` hypertable
  (`created_at` time column, mutable status row per payment, indexes for
  provider/status/phone; **no compression**, no retention).
- `migrations/017_payment_rate_limits.sql` — `public.rate_limits` (UNLOGGED) +
  `check_rate_limit(p_key, p_limit, p_window_seconds)`.

### Upsert rules
`payment_uid = 'YO:<TransactionReference>'`. Writes are **update-first under
`pg_advisory_xact_lock(hashtext(payment_uid))`**, so retries never duplicate and
`created_at` stays stable. Timescale outages enqueue a `payment.upsert` job in
the durable bbolt outbox; status reads still query Yo! live.

### Dashboard
- `saltmedia-admin-app/src/app/api/payments/route.ts` calls
  `GET /api/v1/getPaymentMetrics?days=` with the service key; the Go handler
  queries Timescale and returns the same JSON shape as the old BigQuery
  function.
- **No backfill** (by decision): the page shows cutover-onward data. BigQuery and
  Directus are no longer used for payments.

### Email receipts
The existing SMTP mailer + `renderContributionEmail` templates are reused. The
poller reads `analytics.payments WHERE status = 'COMPLETED'` (lookback
`CONTRIBUTION_EMAIL_LOOKBACK_HOURS`, floor `CONTRIBUTION_EMAIL_SINCE`). It uses
the signed-in app user's `payer_email` first (sent at initiate), then the Yo! IPN
`payer_email` when present, then falls back to Firestore subscriptions/users +
Supabase `users`. Anonymous users (no email) are skipped. It claims
`system_emails` key `contribution:<payment_uid>` before sending so each payment
gets exactly one receipt. Unmatched payments are logged `skipped`; when
`CONTRIBUTION_FALLBACK_EMAIL` is set, the admin inbox gets the alert instead.

### KYC
The mesh exposes `getMsisdnKycInfo` (Yo! `acgetmsisdnkycinfo`, API 3.48 §14) and
the BFF proxies it at `/api/v1/bff/payments/yo/kyc`. Per Yo! support, KYC uses
the dedicated sandbox `YO_KYC_API_URL` / `YO_KYC_API_USERNAME` /
`YO_KYC_API_PASSWORD`; payments and status keep using the production
`YO_API_*`. The Flutter form verifies both MTN and Yo! numbers before payment,
and the mesh **re-verifies on `initiateYoDeposit`** so a client cannot bypass
the check. Unverified, blacklisted, lookup-failed and KYC-unavailable numbers
are rejected (fail closed). Results are cached for `YO_KYC_CACHE_TTL_SECONDS`
(default 600) and rate-limited to protect Yo!/the mesh from repeated requests.
The legacy Firebase path and the current Firebase MoMo proxy are not
server-enforced yet; the new app UI still gates them.

### IPN cutover
`YO_IPN_URL`/`YO_FAILURE_URL` remain the **Firebase** webhook URLs so old app
builds are unaffected. Mesh-initiated deposits use the same URLs and
`recordYoPayment` keeps the ledger current. Once the old app is retired, point
the URLs at `https://edge.solofx.net/api/v1/yoIpn` and `/yoFailure` — both
handlers re-query Yo! before writing.

### Env (us1 `supabase-api`, mounted as `payments.env`)
Keep them in **`superbase-cluster/.env`** (gitignored) and deploy that file to
Edge as `/opt/salt-secrets/payments.env` (pass with `--env-file`):
`YO_API_URL`, `YO_API_USERNAME`, `YO_API_PASSWORD`, `YO_KYC_API_URL`,
`YO_KYC_API_USERNAME`, `YO_KYC_API_PASSWORD`, `YO_IPN_URL`,
`YO_FAILURE_URL`, plus the existing `SMTP_*` and `CONTRIBUTION_EMAIL_*` tuning.

### Outbox
`payment.upsert` is a priority job kind (alongside video/radio traffic) so a
Timescale outage does not delay payment replay behind analytics snapshots.

---

## 25. MTN MoMo — new app via mesh, old app via Directus (Nov 2026)

### New app path
```text
App → BFF /api/v1/bff/payments/momo/{initiate,status}
    → Go mesh initiateMomoPayment / checkMomoPaymentStatus
    → MTN RequestToPay / status
    → Timescale payments (provider MTNUG_MOMO)
```
- Mesh re-verifies KYC server-side (same `lookupMsisdnKyc` cache/rate limits as
  Yo) and applies `momo:initiate` / `momo:status` rate limits.
- MTN token is cached in the mesh (`MTN_MOMO_*`).
- No Directus dependency in the new app.

### Callback / IPN
- The mesh sends `X-Callback-Url = MOMO_CALLBACK_URL?reference=<ref>`.
- **The active target is the mesh URL**
  (`https://edge.solofx.net/api/v1/momoCallback`). The Directus flow URL is
  commented out for the legacy/cutover path.
- New-app MoMo no longer creates Directus rows while the mesh callback is
  active. Old-app MoMo still uses the Directus flow.
- The MTN dashboard default callback can remain the CMS URL until cutover; the
  per-request mesh callback overrides it. Switching the dashboard default is a
  config change, no app update.
- The mesh callback re-queries MTN status before writing; it does not trust the
  callback body.

### Old app (unchanged)
Firebase `proxyMomoPayment` → Directus flow remains as-is. Old-app MoMo records
stay in Directus; they are not synced to Timescale and are not included in the
Timescale dashboard/receipt poller.

### BFF auto-update
Pushes touching `packages/saltmedia_bff/**` on `backup-play-pause-fix` build and
publish `ghcr.io/solog80/saltmedia-bff:latest`; Watchtower updates Edge/eu1/ug.
All BFF nodes need `GO_API_URL` + `MESH_SERVICE_KEY`; Edge needs the Watchtower
label.

### Current limitation
MTN’s Validate Account Holder permission is still denied, and Yo’s
`acverifyaccountvalidity` is unsupported for these providers. KYC therefore
verifies identity/blacklist, not mobile-money enablement; a registered
non-MoMo number passes KYC and fails at RequestToPay.

---

## 26. Go BFF (`salt-bff`) Migration Plan (Dec 2026) ⏳

Full specification: [`docs/GO_BFF_MIGRATION_PLAN.md`](GO_BFF_MIGRATION_PLAN.md).

### Summary
- **Goal:** Replace the Dart BFF container (`packages/saltmedia_bff`, 3,750 lines) with a dedicated Go `salt-bff` container on `us1`, `eu1`, and `ug` with **zero Flutter app changes**, **zero downtime**, and **unchanged zero-secret isolation**.
- **Why keep `salt-bff` separate from `salt-gofn`:** Preserves strict privilege separation—public keyless/Firebase routes stay isolated from privileged service-role admin, TimescaleDB, and Yo!/MTN handlers in `supabase-api`.
- **Current state (Dec 2026):**
  - Dart BFF baseline on QNAP (`ug`): **86.55 MiB RAM / 0.07% CPU** after 7 days uptime.
  - Dart stopgap shipped (`saltmedia` commit `686e7ab`): shared `http.Client`, pre-encoded RAM byte caches (catalog/EPG/news/events), bounded maps, `GO_API_URL` routing fix for news/Bible, 5-min Firebase token cache, and `events:active` edge+RAM caching (`chat` remains strictly uncached).
  - Cloudflare `cf-cache-status: HIT` verified live on `/catalog`, `/epg`, `/ads`, `/news/articles`, and `/redis/get/events:active` (combined into the EPG Cache Rule).
  - Go `salt-bff` (`bff/`) implemented for all 41 routes (Waves 1–3, zero external deps, 7.2 MB static Linux binary), 24/24 `-race` tests passing, 13/13 live shadow parity probes passing against QNAP Dart BFF, and GHCR workflow `.github/workflows/go-bff-image.yml` publishing `ghcr.io/solog80/salt-bff:latest`.
- **What the Go port adds:** Multi-core goroutines, `singleflight` stampede protection, pre-gzipped `[]byte` SWR caches, local Firebase JWKS RSA verification (<0.1 ms), streaming WHEP proxy, and a single backend language (Go) across the entire cluster.
- **Cutover path:** Shadow parity diff (`:8089` vs `:8080`) → Envoy Strangler Fig waves (live 2s LDS reload) → Watchtower rollout across `us1`/`eu1`/`ug` using existing `saltmedia-bff.env` files verbatim.
