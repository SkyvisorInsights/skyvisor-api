# skyvisor-api — Go backend audit

Date: 2026-09-03 · Branch: `make-the-business-tier-honest` · Go 1.27.0 · ~19k hand-written LOC (30k with tests)

## 1. Summary

- **The code is in good shape.** `go vet`, `golangci-lint` (0 issues) and the full race-enabled test suite all pass. There is no sloppiness class here: SQL is parameterised throughout, every outbound HTTP client carries an explicit timeout, request bodies are capped, the pool is tuned, shutdown ordering is deliberate and commented.
- **The real risk is not correctness, it is operability.** The service exposes no metrics and has no rate limiting. Infra already annotates the pods for Prometheus scraping, so the platform expects a `/metrics` endpoint that does not exist. Going live in this state means going live blind.
- **Two memory/throughput defects will only appear under real load**, which is exactly why they are unresolved today at zero users: an in-process cache that never evicts, and a watch-refresh loop that runs strictly serially against a 12-second-timeout network call.
- **One request-path N+1** on the watch list endpoint. Small blast radius today, linear in watches per account.
- **Business-tier billing is still hardcoded to Pro** at two call sites. This is a known, documented product gap rather than a new discovery, and it stays a launch blocker for any self-serve Business path.

## 2. Tool results

| Tool | Result | Notes |
|---|---|---|
| `go vet ./...` | clean | no diagnostics |
| `golangci-lint run ./...` | **0 issues** | config at `.golangci.yml` |
| `go test -race -count=1 ./...` | **all pass** | 21 packages with tests, 12 without |
| `GOWORK=off go build ./...` | pass | CI parity confirmed, no `go.work` masking |
| `staticcheck ./...` | **could not run** | installed binary predates Go 1.27: `export data version 4 is greater than maximum supported version 2`. Upgrade with `go install honnef.co/go/tools/cmd/staticcheck@latest` before relying on it. |
| `govulncheck ./...` | **not run** | binary absent; install via `go install golang.org/x/vuln/cmd/govulncheck@latest`. Run before adding the new dependencies in §4. |

## 3. Findings

| ID | Sev | Area | File:line | Problem | Fix | Effort |
|---|---|---|---|---|---|---|
| G1 | P0 | Observability | `internal/httpapi/router.go:74-101` | No `/metrics` endpoint. Infra sets `prometheus.io/scrape: "true"` on port 8080, so Alloy scrapes nothing. No error-rate, latency or saturation signal in production. | Mount `promhttp` alongside `/healthz`; add request duration/count middleware | M |
| G2 | P0 | Availability | `internal/httpapi/router.go:74-93` | No rate limiting anywhere in the middleware stack. `/public/shares/{token}` and `/public/trust-shares/{token}` are unauthenticated and reach Postgres and the metered upstream flight provider. | `go-chi/httprate`: per-IP on public routes, per-account on `/v1`; exclude SSE | M |
| G3 | P0 | Memory | `internal/aviation/cache.go:13-24`, `:107-113` | `entries map[string]cacheEntry` has no eviction, only lazy TTL checks on read. Keys are arbitrary flight numbers and list queries, so cardinality grows for the pod's whole lifetime. A slow leak, not a hypothetical one. | Port the bounded LRU+TTL from `internal/situation/pointcache.go` | M |
| G4 | P0 | Latency | `internal/watches/worker.go:48-61` | `poll` refreshes every active watch sequentially. Each `refresh` does a network lookup with a 12s timeout (`worker.go:65-68`) on a 45s tick. Roughly four slow watches can overrun the tick and delay every alert behind them. | Bounded fan-out; copy the semaphore + WaitGroup from `internal/situation/scheduler.go:148-163` | M |
| G5 | P0 | Billing | `internal/httpapi/billing.go:138`, `:163` | Checkout completion and subscription events both grant `domain.PlanPro` unconditionally. A Business purchase would charge Business and grant Pro. | Price-ID → plan map before any self-serve Business button ships | M |
| G6 | P1 | Throughput | `internal/httpapi/watches.go:63-70` | N+1: one `shareStore.GetByWatch` query per watch (`internal/shares/postgres.go:89-97`). Linear in watches per account, on a hot authenticated route. | Add `GetByWatches` batch method using `watch_id = ANY($2)` | S |
| G7 | P1 | Throughput | `internal/aviation/cache.go:115-131` | `waitGate` serialises **all** upstream lookups on one mutex and one `lastCall`, so unrelated flight numbers queue behind each other at 200ms apart. Deliberate upstream protection, but it is a global chokepoint. | Keep the global limit, switch to `golang.org/x/time/rate` token bucket so bursts absorb instead of queue | M |
| G8 | P1 | Ingestion | `internal/situation/postgres.go:81-125` | Per-row upsert loop inside one transaction, while `ReplacePlaces` at `:434` already uses `CopyFrom` because "round trips dominate". | Batch the fingerprint-guarded upsert. Daily cadence, not request path, so not P0. | M |
| G9 | P1 | Reliability | `internal/integrations/service.go:340` | Webhook delivery records an attempt but has no retry, backoff or dead-letter. A dropped delivery into a customer system is silent. | Retry with exponential backoff + dead-letter table. Matches Gate B4 in `LAUNCH-PLAN.md`. | L |
| G10 | P2 | Testing | `internal/shares`, `internal/trips`, `internal/teams`, `internal/pats`, `internal/devices`, `internal/database` | Six stores with zero test files. `internal/shares` is where the G6 fix lands. | Add store tests alongside the G6 fix | M |
| G11 | P2 | Ops | `internal/httpapi/router.go` | No `net/http/pprof`, so no live profiling when something does go wrong. | Mount behind the admin token | S |
| G12 | P2 | Supply chain | `Dockerfile:15` | Runtime is `alpine:3.22`, not distroless. Non-root user is set correctly (`:20`); no `HEALTHCHECK` (Kubernetes probes cover this). | Optional move to distroless static | S |

## 4. P0 details

### G1 — no metrics endpoint

Root cause: the router builds a full middleware stack (RequestID, otelchi, Sentry, Recoverer, securityHeaders, Compress) but never registers a metrics handler. Tracing goes to Alloy over OTLP and errors go to Sentry, so traces and exceptions are covered; rates, latencies and saturation are not.

Approach: register `promhttp.Handler()` next to `/healthz` at `internal/httpapi/router.go:98`, outside the OIDC-guarded `/v1` group. Add a small middleware recording request count and duration by route pattern and status. Route pattern must come from `chi.RouteContext(r.Context()).RoutePattern()`, never the raw path, or the metric cardinality explodes on IDs and tokens.

Test first: assert `GET /metrics` returns 200 with a body containing `# HELP`, and that a request to a known route increments its counter.

### G2 — no rate limiting

Root cause: no limiter dependency exists in the module. The two public share routes at `router.go:125` and `:127` are the exposed surface. They read Postgres and, for shares carrying a live flight, the metered upstream provider. An unauthenticated loop against a leaked share token burns the provider quota.

Approach: `go-chi/httprate`. Per-IP limit on the two `/public/*` routes; per-account limit inside `/v1` keyed on the authenticated account ID. Skip the SSE stream route, which holds connections open by design and whose `WriteTimeout=0` exemption is already documented. Limits read from config so they can be tuned without a rebuild.

Test first: N+1 requests past the configured limit returns 429; a request under the limit returns normally; SSE route is unaffected.

### G3 — unbounded aviation cache

Root cause: `putFlight`/`putList` insert without a ceiling and nothing ever evicts. The fix already exists in this codebase — `internal/situation/pointcache.go` is a fixed-capacity LRU with TTL, and its doc comment names `internal/aviation` explicitly as the pattern it exists to avoid.

Approach: give `CachedSource` the same `container/list` LRU structure. Add `AVIATION_CACHE_MAX_ENTRIES` to `internal/config/config.go` with a default around 5000. Keep the existing TTL semantics unchanged so cache-hit behaviour does not shift.

Test first: insert more distinct keys than the capacity, assert the entry count stays at the cap and that the most recently used key survives while the least recently used is gone.

### G4 — serial watch worker

Root cause: `poll` is a plain `for` over `ListActive` calling `refresh` inline. The situation scheduler solved this same problem with a bounded fan-out and even documents why the ceiling exists ("without a ceiling..." at `scheduler.go:38`).

Approach: add a `MaxConcurrent int` field to `watches.Worker` mirroring `situation.Scheduler`, with a package default. Copy the `slots := make(chan struct{}, limit)` plus `sync.WaitGroup` shape from `scheduler.go:148-163`, preserving the existing per-iteration `ctx.Err()` bail-out. Wire from `cmd/api/main.go` with a `WATCH_POLL_CONCURRENCY` config default of 8. Note the interaction with G7: the global upstream gate still serialises the actual provider calls, so concurrency here mainly hides database and alert-dispatch latency until G7 lands.

Test first: a fake store returning N watches and a fake flight source that blocks; assert no more than `MaxConcurrent` refreshes are in flight simultaneously, and that cancelling the context stops the poll promptly.

### G5 — Business tier grants Pro

Root cause: two hardcoded `domain.PlanPro` constants in the webhook path. Stripe signature verification itself is implemented correctly (`internal/billing/stripe.go:189-297`: timestamped HMAC-SHA256, `hmac.Equal`, multiple candidate signatures), so this is purely a plan-mapping gap. Out of scope for this audit's fix pass, per the agreed scope; it stays on the launch checklist.

## 5. Security notes

Clean on every item checked:

- Admin token comparison is constant-time (`internal/httpapi/admin.go:42`, `subtle.ConstantTimeCompare`).
- Stripe webhook signatures are verified with a timestamped HMAC and `hmac.Equal`.
- Outbound integration webhooks are HMAC-SHA256 signed per integration (`internal/integrations/service.go:119`).
- No secrets or credentials appear in any `slog` call.
- All SQL is parameterised; no string-concatenated queries.
- No `context.Background()` in any request path. The occurrences in `cmd/api/main.go` are shutdown, telemetry flush and lease release, which is correct.
- Request bodies capped centrally via `http.MaxBytesReader` in the shared `decodeJSON` helper.
- `securityHeaders` middleware is applied globally.

Open item: `createTrustShare` bypasses the shared `decodeJSON` helper and so misses the body cap and `DisallowUnknownFields`, per the prior handoff notes. Authenticated and plan-gated, so low severity, but worth folding into the next touch of that file.

## 6. Modernisation notes (Go 1.27)

The codebase is already idiomatic and current. It uses `min`/`max`, `slices`, `errors.Is`, `log/slog` with context variants, and `signal.NotifyContext`. Nothing here is a defect; these are only worth doing opportunistically:

- The bounded fan-out in G4 is a natural place for `sync.WaitGroup.Go` rather than a manual `Add`/`go func`/`defer Done` triplet.
- Several polling loops could read as range-over-func iterators, but the explicit `select` on ticker plus `ctx.Done()` is clearer for this shape. Leave them.
- `sync.OnceValue` would tidy any lazily built singletons if more appear; none currently justify it.

## 7. Observability gaps

| Signal | State |
|---|---|
| Traces | OTel OTLP to Alloy, opt-in via `OTEL_EXPORTER_OTLP_ENDPOINT`. Works. |
| Errors | Sentry, opt-in via `SENTRY_DSN`. Works. |
| Logs | `slog` with context; shipped by Alloy's pod tailer. Works. |
| **Metrics** | **None.** Pods are annotated for scraping but expose nothing. G1. |
| **Profiles** | **None.** No pprof. G11. |
| Dashboards / alerts | None for this service in the infra repo. Covered in the infra runbook. |

## 8. Test coverage gaps

The suite is genuine: 21 packages with tests, all passing under `-race`. Gaps worth closing, in order:

1. `internal/shares` — no tests at all, and the G6 batch method lands here.
2. `internal/trips`, `internal/teams`, `internal/pats`, `internal/devices` — store packages with no tests. Postgres implementations are verified by reading only; there is no Postgres integration harness in this repo, so the only real exercise they get is a manual smoke pass.
3. `internal/watches` — needs the concurrency test from G4.
4. `internal/aviation` — needs the eviction test from G3.

## 9. P0 fix log

Branch `audit/2026-09-p0`, cut from `make-the-business-tier-honest`. Each fix was written test-first.

| ID | Status | Commit | Test written first |
|---|---|---|---|
| G3 bounded cache | **fixed** | `f5e311d` | eviction at capacity; least-recently-used entry evicted, most-recently-used survives |
| G4 concurrent watch worker | **fixed** | `426f67d` | bounded parallel refresh reaches the ceiling and never exceeds it; cancelled context stops the poll |
| G6 N+1 batch shares | **fixed** | `488d7fb` | batch returns only requested watches; other accounts' shares do not leak; expired shares omitted |
| G1 `/metrics` | **fixed** | `1c4412c` | endpoint served unauthenticated; requests labelled by route pattern; unmatched paths do not leak into labels |
| G2 rate limiting | **fixed** | `a810abe` | 429 past the limit; limits are per-client not global; health probes exempt; disabled when unconfigured |
| G5 Business plan map | out of scope this pass | | |

New configuration, all with safe defaults:

| Variable | Default | Effect |
|---|---|---|
| `AVIATION_CACHE_MAX_ENTRIES` | 5000 | cache ceiling |
| `WATCH_POLL_CONCURRENCY` | 8 | simultaneous watch refreshes |
| `PUBLIC_RATE_LIMIT_PER_MINUTE` | 60 | per client IP on public routes |
| `AUTH_RATE_LIMIT_PER_MINUTE` | 300 | per account on `/v1` |

Add these to `secrets/skyvisor/skyvisor-runtime.example.yaml` when tuning away from the defaults.

Verification after the last fix:

| Check | Result |
|---|---|
| `go vet ./...` | clean |
| `golangci-lint run ./...` | 0 issues |
| `go test -race -count=1 ./...` | all pass |
| `GOWORK=off go build ./...` | pass |
| `govulncheck ./...` | **0 reachable vulnerabilities** (3 in required modules, none called) |
| `skyvisor-go-shared`, `skyvisor-mcp`, `skyvisor-insight-client` | build and test clean, unaffected |

New dependencies: `github.com/prometheus/client_golang v1.24.1`, `github.com/go-chi/httprate v0.16.0`.
