# SaltMedia Go BFF (`salt-bff`)

Stdlib-only Go 1.25 replacement for the Dart BFF (`packages/saltmedia_bff`).
Designed to run as a drop-in zero-secret gateway on `us1:8080`, `eu1:8088`, and `ug:8088`
with **zero Flutter app changes**.

See [../docs/GO_BFF_MIGRATION_PLAN.md](../docs/GO_BFF_MIGRATION_PLAN.md) for the full
migration architecture and rollout phases.

## Status (Wave 1 Scaffold)

Implemented in this scaffold:
- Core runtime: `config` (full env parity with `saltmedia-bff.env`), pooled `httpclient`,
  pre-encoded + pre-gzipped `atomic.Pointer` SWR cache + stdlib `singleflight`, bounded TTL
  cache, Cloudflare purge client, and `Cache-Control` middleware.
- `internal/epg`: 1:1 port of `epg_occurrence.dart` + `epg_window_filter.dart` with all
  unit test vectors from `epg_window_filter_test.dart`.
- Wave 1 routes:
  - `GET /healthz`
  - `GET /api/v1/bff/ondemand/catalog`, `POST /api/v1/bff/ondemand/purge-cache`, `POST /api/v1/bff/ondemand/purge-cache-admin`
  - `GET /api/v1/bff/share/show/{showId}`
  - `GET /api/v1/bff/epg`, `POST /api/v1/bff/epg/purge-cache`
  - `GET /api/v1/bff/ads`
  - `GET /api/v1/bff/news/articles`, `GET /api/v1/bff/news/article`, `GET /api/v1/bff/news/menu`, `POST /api/v1/bff/news/purge-cache`
  - `GET /api/v1/bff/bible/chapter`, `GET /api/v1/bff/bible/compare`
  - `GET /api/v1/bff/redis/get/events:active` (SWR RAM + CF cacheable)
- `tools/parity-diff`: shadow comparison tool to diff Dart BFF (`:8080`) vs Go `salt-bff` (`:8089`).

Next waves (see migration plan):
- Wave 2: `/chat` (uncached), `/payments/{yo,momo}/*`, `/whep/*`, `/return-feed/status`, `/sfx/sign`, `/streams/{id}`, `/bunny/collections`, generic `/redis/*`.
- Wave 3: `/auth/device/*`, `/tv`, `/tv-login`, `/auth/otp/*`, `/broadcast/*`, `/radio/*` (AMI + `RADIO_REALTIME_SYNC`).

## Local Development

```sh
cd bff
go test -race ./...
PORT=8089 GO_MESH_URL=http://127.0.0.1:5556/rest/v1 go run ./cmd/salt-bff
```

## Shadow Parity Diff (Dart vs Go)

```sh
go run ./tools/parity-diff \
  -dart http://127.0.0.1:8080 \
  -go   http://127.0.0.1:8089
```

## Docker Build

```sh
docker build -t salt-bff:latest .
```
