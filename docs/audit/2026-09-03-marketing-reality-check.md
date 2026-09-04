# Marketing claims — reality check against code

Date: 2026-09-03 · Checks `LAUNCH-PLAN.md`, `marketing-plan.md`, `marketing-and-moat.md`, `PRICING.md` and `FEATURES.md` against the workspace as it stands

This does not rewrite the marketing documents. It marks each material claim **True**, **Stale** or **False** with the code that decides it, so the copy can be trusted or corrected before anyone reads it.

## 1. Headline claims

| Claim | Source | Verdict | Evidence |
|---|---|---|---|
| "27 MCP tools" | LAUNCH-PLAN §0, marketing-plan §1 | **True** | 27 `AddTool` registrations in `skyvisor-mcp/cmd/skyvisor-mcp/main.go` |
| "Nine-layer global situation monitor" | LAUNCH-PLAN §0 | **True** | nine feed constructors: aviation weather, EONET, FIRMS, GDACS, GDELT, NOTAM, ReliefWeb, USGS detailed, USGS notable |
| "Situation Monitor is off by default" | LAUNCH-PLAN A3 | **True** | `SituationEnabled: envTruthy("SITUATION_ENABLED")` (`internal/config/config.go:110`) defaults false |
| ACLED conflict layer removed | FEATURES.md | **True** | no `conflict.acled` in the registry |
| "Stripe checkout, OIDC auth, PostHog instrumentation" shipped | LAUNCH-PLAN §0 | **True** | all three present and wired |
| "Business tier cannot be bought" | LAUNCH-PLAN A2, PRICING.md | **True, unchanged** | `internal/httpapi/billing.go:138` and `:163` grant `domain.PlanPro` unconditionally. A Business purchase charges Business and grants Pro. |
| "Durable webhook delivery missing" | LAUNCH-PLAN B4 | **True** | `internal/integrations/service.go:340` records a delivery attempt; no retry, backoff or dead-letter anywhere in the package |
| "Zero users, strangers-count 0" | marketing-and-moat §4.1 | **True** | nothing is deployed; there is no URL to have users at |

## 2. Claims that have gone stale

| Claim | Source | Now |
|---|---|---|
| "`skyvisor-infra` ingress hosts are still literal `REPLACE`, the cluster is unapplied" | LAUNCH-PLAN §0, A1 | **Stale in its details, correct in its conclusion.** `skyvisor-infra` was archived on 2026-08-28 and Skyvisor moved onto the shared platform cluster. Real hosts are configured, all six Helm renders pass, and ArgoCD Applications exist. But every `image.tag` is still `bootstrap` and `secrets/skyvisor/` holds only `.example.yaml` templates, so nothing is running. The blocker moved from "no cluster" to "no image and no secrets". |
| "Apply the cluster" as the single dominant action | LAUNCH-PLAN §10 | **Stale.** The cluster is applied and hosts LuminaVault and others. The equivalent action now is: seal four secrets per environment, publish a first image, promote. |
| "No rate limiting" as an open risk | implied throughout | **Now false.** Fixed on branch `audit/2026-09-p0` (commit `a810abe`): public routes limited per IP, `/v1` per account. |
| "No metrics endpoint" | not previously stated | **Now false.** Fixed in commit `1c4412c`. The pods were annotated for Prometheus scraping and served nothing; they now serve `/metrics`. |

## 3. Claims that are not yet true

`LAUNCH-PLAN.md` §3 already lists four claims not to make. All four still hold, and the code agrees:

| Claim to avoid | Still correct to avoid |
|---|---|
| "Predicts delays" | Yes. No model exists and `DATA_RIGHTS.md` forbids training. |
| "Real-time worldwide coverage" | Yes. Skyvisor consumes a provider; it operates no receiver network. |
| "Trusted by ops teams" | Yes. Zero users. |
| "Full NOTAM / fire / humanitarian coverage" | Yes. Those three layers are credential-gated and have never run against live credentials. |

One to add:

| New claim to avoid | Why |
|---|---|
| Anything implying an iOS app exists | `skyvisor-ios` is a SwiftPM library with no app target, no `Info.plist` and no entitlements. Nothing can be installed on a device. |

## 4. App Store copy

`marketing-plan.md` §2 contains paste-ready App Store material: four subtitle options, a keyword seed, a full description and a screenshot narrative. The copy is well judged and honest about MCP being desktop-first. It is also **premature**, and by more than the marketing plan assumes.

The plan says "iOS scaffold advanced". That is true of the code and false of the product: there is no app target, so there is nothing to submit, screenshot, or send to TestFlight. Two specific corrections:

- **"Live Activities" and push cannot be claimed.** Both are implemented in Swift and neither can run: Live Activities need `NSSupportsLiveActivities` in an `Info.plist` that does not exist, and push needs an `aps-environment` entitlement that does not exist. Separately, the APNs credentials are absent from the infra secret template, so the server side is unconfigured too.
- **Screenshots cannot be produced.** The narrative order in §2 assumes a running app.

This does not conflict with the launch plan's own instruction not to submit this quarter. It sharpens it: the reason is not only the review queue, it is that the artefact does not exist.

## 5. Gate A refresh

| # | Gate A item | Status |
|---|---|---|
| A1 | Not deployed | **Open, redefined.** Infra merged onto the platform; blocked on secrets and a first image, not on a cluster. |
| A2 | Business tier cannot be bought | **Open, unchanged.** Two hardcoded `PlanPro` grants. |
| A3 | Situation Monitor off, three layers unverified | **Open, unchanged.** Default remains false. |
| A4 | Push and email unproven | **Open, and worse than recorded.** Email via Resend is plausible and untested. Push cannot work at all: no APNs configuration server-side, no entitlement client-side, no app to receive it. |

Gate B is unchanged, except that B4 (durable webhooks) is confirmed in code as a missing capability rather than a partial one.

Gate C is unchanged. The MCP server is still listed in no registry, which remains the cheapest available distribution move.

## 6. Distance to market, ranked

Ordered by what unblocks the most with the least work.

1. **Seal the four secrets and publish a first image.** Everything else is downstream. The runbook at `platform/infra/docs/skyvisor-runbook.md` has the exact steps.
2. **List the MCP server.** Still an afternoon, still a near-empty category, still listed nowhere.
3. **Turn the situation monitor on.** It is the best screenshot in the product and it ships disabled.
4. **Verify the three credential-gated feeds** against live credentials, so the situation copy is honest.
5. **Prove email alerts end to end.** The core Pro promise.
6. **Add the price-to-plan map** before any self-serve Business button exists.
7. **Durable webhook delivery** before any operations account receives one.
8. **Create the iOS app target** before any App Store work begins.

Items 1 through 5 are the difference between a product that cannot be used and one that can. Items 6 through 8 are the difference between one that can be used and one that can be sold.

## 7. Honest summary

The marketing documents are unusually rigorous. They already refuse the claims the code cannot support, they already name the supply-versus-demand imbalance, and their central judgement is correct: the product is not blocked on features.

Two things have changed since they were written. The infrastructure blocker moved from "no cluster" to "no secrets and no image", which is a smaller problem than the documents describe. And the mobile story is weaker than they describe, because a SwiftPM library is not an app.

The strategic conclusion is unchanged and worth repeating: the supply side is far ahead of the demand side, and the strangers-count is still zero.
