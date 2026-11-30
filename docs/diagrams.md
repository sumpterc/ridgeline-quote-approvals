# Diagrams

## Draft to approved quote

```mermaid
flowchart LR
  D([Draft quote<br/>from extraction team]) --> DUP{Same RFQ and lines<br/>in last 24h?}
  DUP -- yes --> DQ[duplicate_of set<br/>no approval request]
  DUP -- no --> P[Price each line<br/>contract if valid, else list<br/>then proposed discount]
  REP[(Reporting export<br/>read-only, nightly)] -.-> P
  P --> S[Stock check<br/>timeout, 4 attempts, backoff]
  STK[(Stock API<br/>read-only, hourly)] -.-> S
  S --> E[Effective discount<br/>1 - net / list]
  E --> R{Rules from<br/>approval_rules.json}
  R -- "15% or less and under $25k" --> SO[Specialist only]
  R -- "over 15% to 25% or $25k+" --> RM[Regional manager<br/>or backup if out]
  R -- "over 25%" --> VP[VP of Sales]
  SO --> SP[[Quote specialist reviews<br/>every quote, resolves flags]]
  RM --> SP
  VP --> SP
  SP -- specialist_only --> A([Approved, ready to send])
  SP -- approver_required --> AP[[Routed approver signs]]
  AP --> A
  P -. low confidence, expired contract,<br/>unreadable row .-> F[/Specialist review flags/]
  S -. not found, out of stock, stale,<br/>unavailable after retries .-> F
  F -.-> SP
  classDef flag fill:#fbece7,stroke:#b3412a,color:#7a2a1a
  classDef human fill:#e6f1f1,stroke:#0b5d63,color:#0b3f43
  class F,DQ flag
  class SP,AP,A human
```

Coral: flagged or stopped, never guessed. Teal: a person acts. Dotted: read-only data and flags. Nothing writes to SAP.

## Approval workflow

Every transition writes an audit event (actor, role, action, time, status before and after), saved atomically with the quote change.

```mermaid
stateDiagram-v2
  [*] --> pending_specialist: system routes draft
  [*] --> duplicate: same RFQ and lines
  pending_specialist --> approved: specialist approves (specialist_only)
  pending_specialist --> pending_approver: specialist approves (approver_required)
  pending_approver --> approved: routed approver approves
  pending_specialist --> rejected: reject with reason
  pending_approver --> rejected: reject with reason
  approved --> [*]
  rejected --> [*]
```

The production deployment diagram is in [README.md](../README.md#production).
