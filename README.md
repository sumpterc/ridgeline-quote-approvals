# Ridgeline Quote Approvals

## Repository

https://github.com/sumpterc/ridgeline-quote-approvals

## How to Run

Requires Go 1.24+ and Python 3.9+ (for the mock stock API only). Put the challenge data pack in `data/` (it is git-ignored, not redistributed).

```sh
# 1. Start the mock stock API (port 8080; 10% of requests fail with 503 by default)
python3 data/mock_stock_api.py

# 2. Process the 10 sample drafts at the policy's "now" (Mon 2026-10-12 09:30 Central)
#    and write outputs/routing_results.json. -reset starts from an empty quote store.
go run ./cmd/ridgeline process -reset

# 3. Start the review/approve API on :8000 (simulated clock starting at the policy time)
go run ./cmd/ridgeline serve -now 2026-10-12T09:30:00-05:00

# 4. Run the tests (approval tiers, backup approver, duplicates, roles, API, retries)
go test ./...
```

Configuration comes from environment variables (names in `.env.example`, no values). Unset means the local default:

| Variable | Default |
|---|---|
| `RIDGELINE_STOCK_API_URL` | `http://localhost:8080` |
| `RIDGELINE_STOCK_TIMEOUT` / `_MAX_ATTEMPTS` / `_BACKOFF` / `_MAX_BACKOFF` | `2s` / `4` / `250ms` / `2s` |
| `RIDGELINE_DATA_DIR` | `data` |
| `RIDGELINE_STORE_PATH` | `store/quotes.json` |
| `RIDGELINE_RULES_PATH` | `config/approval_rules.json` |
| `RIDGELINE_ADDR` | `:8000` |

API (identify with the `X-User-ID` header, e.g. `S01` specialist, `U04` director):

| Method & path | Purpose |
|---|---|
| `GET /health` | Reporting export age, malformed export rows, quote counts (no auth) |
| `GET /quotes?mine=true&status=` | List quotes; `mine=true` = waiting for the caller |
| `GET /quotes/{id}` | One quote: priced lines, stock, flags, routing, approvals |
| `POST /quotes/{id}/approve` | `{"comment": "..."}`; a comment is required when the quote has flags |
| `POST /quotes/{id}/reject` | `{"comment": "reason"}`; a reason is required |
| `PATCH /quotes/{id}` | Edit (stubbed): returns 501 explaining how an edit reprices and reroutes |
| `GET /quotes/{id}/audit`, `GET /audit` | Audit trail for one quote, or all |
| `POST /drafts` | Submit a new draft (quote specialists) |

```sh
curl -s -H 'X-User-ID: S01' 'localhost:8000/quotes?mine=true'
curl -s -X POST -H 'X-User-ID: S02' -d '{"comment":"prices checked"}' localhost:8000/quotes/DQ-24106/approve
curl -s -X POST -H 'X-User-ID: U04' localhost:8000/quotes/DQ-24106/approve
curl -s -H 'X-User-ID: U05' localhost:8000/quotes/DQ-24106/audit
```

## Approach

Go service, one package per concern under `internal/`:

- **Pricing** (`engine`): each line uses the customer's contract price when valid today (inclusive dates), otherwise list price. An expired contract uses list price and flags the line. The draft's proposed discount is applied on top. Money is integer cents. **Effective discount** = 1 − net total / list total, from the actual priced lines.
- **Reporting data** (`reporting`): the nightly CSV export is loaded read-only into memory. A malformed row never fails the whole load: it is skipped, listed on `/health`, and only the quotes that use it are flagged (an unreadable contract row is priced at list *provisionally* and flagged). Only a missing file or unreadable header stops startup.
- **Stock** (`stock`): batched lookups (50 parts per call) with timeout, retries and backoff. Not found, out of stock everywhere and readings older than 24h flag the line.
- **Routing** (`rules`): the policy lives in `config/approval_rules.json`: discount and net-total thresholds, approver roles, confidence threshold, staleness limits, duplicate window. Approvers, regions, out-of-office dates and backups come from the reporting export. The higher tier wins; an out-of-office approver falls through the backup chain (with a loop guard). If nobody is available, the quote waits with `approver_id: null` and a flag for the specialist to arrange an approver. It is never auto-approved.
- **Workflow** (`service`, `store`): every quote starts at `pending_specialist`. A quote specialist reviews every quote (and must comment to approve a flagged one); `specialist_only` quotes are then approved, others go to `pending_approver` for the routed approver only. "Approved" means ready to send: the service never sends a quote and never writes to SAP.
- **Audit**: every action (system routing, each approve/reject) records actor, role, action, timestamp and status before/after, saved atomically with the quote change.
- **Output** (`output`, `cmd/ridgeline`): `process` writes `outputs/routing_results.json` in draft order. A duplicate has null net total, discount and approver.

**Stubbed:** editing a quote (an edit would re-run pricing, stock and routing, since a bigger discount can move a quote up a tier, return it to `pending_specialist`, clear earlier approvals and audit before/after values); identity (a header instead of SSO); storage (a JSON file instead of Postgres); the stock API (the provided mock).

**The decision that matters most:** routing uses the *effective* discount from real prices, not the discount the draft proposes. Contract prices stack under the proposed discount, so DQ-24103 proposes 22% (regional manager) but is really 26.22% off list, so it goes to the VP. Routing on the proposed number would let deep discounts skip the approver the policy requires.

## Reliability

- **Stock API retries:** each attempt has a 2s timeout; up to 4 attempts with exponential backoff (250ms, ±20% jitter, capped at 2s), honouring `Retry-After`. 503, other 5xx, 429, timeouts and network errors are retried; other 4xx fail fast. When retries are exhausted the quote gets a whole-quote flag "stock unavailable after retries". It is still priced and routed, not blocked and not guessed. All settings are environment variables.
- **Stale data:** a reporting export older than 36h flags every quote ("confirm prices"); stock readings older than 24h flag the line. `/health` shows export age and malformed rows and reports `degraded`.
- **Duplicates:** same `rfq_id` and same lines (part, quantity, unit; order ignored) within 24h is a `duplicate` with `duplicate_of`. No pricing, stock calls or approval request, and it cannot be approved. Re-sending the same `draft_id` is idempotent.
- **Double approvals / lost quotes:** check-and-change happens under one lock, so a second approval gets 409. Every change and its audit event are written together via temp file + fsync + rename, so a crash can't leave a quote without its audit record.
- **Roles:** only a `quote_specialist` acts at the specialist stage; only the routed approver (backup already applied) acts at the approver stage, and the same person can't sign both. Unknown users get 401, wrong role 403. Production replaces the header with SSO (OIDC) tokens, with roles from Ridgeline's directory.
- **Tests:** `go test ./...` covers each approval tier and the 15% / 25% / $25,000 boundaries, the backup and backup-chain fallback, no available approver, duplicates, role checks, double and concurrent approval, retry behaviour, malformed rows and the API.

## Production

```mermaid
flowchart LR
    EXT[RFQ extraction service] -->|draft quotes, service auth| GW[API gateway + SSO / OIDC]
    USERS[Specialists, managers, VP] -->|review & approve| GW
    GW --> SVC[Quote approval service<br/>containers, 2+ replicas]
    SVC --> PG[(Postgres<br/>quotes + append-only audit)]
    SVC -->|read-only| REP[(Nightly reporting DB<br/>read replica)]
    SVC -->|read-only, retries| STK[Hourly stock API]
    CFG[(Approval rules<br/>versioned config)] --> SVC
    SVC --> NOTIF[Email / Teams notifications]
    SVC --> MON[Metrics, logs, alerts]
    SAP[(SAP - system of record)] -.->|nightly export, existing| REP
    SVC -. no writes .-x SAP
```

**Deployment and integration**
- Containers on Ridgeline's internal platform behind the API gateway and SSO; Postgres for quotes and an append-only audit table (INSERT-only grants), retained per Ridgeline policy.
- Read-only credentials for the reporting replica and the stock API. Nothing has write access to SAP: approved quotes are sent through the existing quoting process, and SAP gets data from its own sources.
- The extraction service submits drafts with service credentials; the submitter is recorded in the audit log.

**Monitoring**
- Time from draft to approval (p50/p95) by tier and by stage, against the 4–6h baseline; queue depth and oldest waiting quote per approver.
- Stock API error, retry and exhausted-retry rates; reporting export age; malformed rows; flag rates by reason.
- Alerts: quotes with no available approver, export older than 36h, stock unavailable spikes, quotes past an approval SLA.

**Changing approval rules without a code release**
- Thresholds, roles and limits are already data (`config/approval_rules.json`). In production they move to a versioned rules table edited through an admin screen by sales operations, validated on save, with a second-person review and an audit of each change.
- Each quote stores the `rules_version` it was routed under. Approvers, regions, backups and out-of-office dates come from the directory and reporting data, not code.

**With two more weeks**
- Real edit flow (reprice, reroute, reset approvals, field-level before/after audit) and a small review UI.
- Postgres with optimistic locking, SSO, and notifications to the routed approver with escalation to the backup after an SLA.
- Re-check stock just before sending, and an outbox so approval events reach downstream systems exactly once.
- Load and failure testing against the real stock API, and dashboards for the metrics above.
