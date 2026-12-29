# SaltMedia Go BFF (`salt-bff`)

Stdlib-only Go 1.25 replacement for the Dart BFF (`packages/saltmedia_bff`).
Designed to run as a drop-in zero-secret gateway on `us1:8080`, `eu1:8088`, and `ug:8088`
with **zero Flutter app changes**.

See [../docs/GO_BFF_MIGRATION_PLAN.md](../docs/GO_BFF_MIGRATION_PLAN.md) for the full
migration architecture and rollout phases.

## Status (Wave 1 + Wave 2 Complete)

Implemented:
- Core runtime: `config` (full env parity with `saltmedia-bff.env`), pooled `httpclient`,
  pre-encoded + pre-gzipped `atomic.Pointer` SWR cache + stdlib `singleflight`, bounded TTL
  cache, Cloudflare purge client, `Cache-Control` middleware, local RS256 Firebase JWT
  verifier (`internal/auth`), and HMAC handshake middleware.
- `internal/epg`: 1:1 port of `epg_occurrence.dart` + `epg_window_filter.dart` with all
  unit test vectors from `epg_window_filter_test.dart`.
- **Wave 1 routes:** `/healthz`, `/ondemand/catalog`, `/ondemand/purge-cache*`,
  `/share/show/{showId}`, `/epg`, `/epg/purge-cache`, `/ads`, `/news/{articles,article,menu,purge-cache}`,
  `/bible/{chapter,compare}`, `/redis/get/events:active` (SWR RAM + CF cacheable).
- **Wave 2 routes:** `/chat` (strictly uncached), `/payments/yo/{initiate,status,kyc}`,
  `/payments/momo/{initiate,status}`, streaming `/whep/{path...}` reverse proxy,
  `/return-feed/status` (local Firebase JWT verified), `/sfx/sign`, `/streams/{streamId}`,
  `/bunny/collections`, generic `/redis/{command}/{key}`, and `/redis/set/{key}` (purges `events:active`).
- `tools/parity-diff`: shadow comparison tool to diff Dart BFF (`:8080`) vs Go `salt-bff` (`:8089`).

Next wave (see migration plan):
- **Wave 3:** `/auth/device/*`, `/tv`, `/tv-login`, `/auth/otp/*`, `/broadcast/*`, `/radio/*` (AMI + `RADIO_REALTIME_SYNC`).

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
