---
last_edited: 2026-12-19
---

# Cron runtime eligibility proposal

Which installations could take the next occurrence of an adapter job?
[Issue #824](https://github.com/kenn-io/kata/issues/824) proposes answering
that question across a project. This note compares options for review.
Kata still reports [local runtime observations](../reference/cron.md#runtime-observations)
and leaves future assignment unknown. Native recurring issues already have
an owning daemon.

Suppose two installations, A on a direct spoke and B behind a relay, both
report the adapter named by a nightly job. Only A selects that job. B's
operator sees one live match locally. If A stops, neither installation can
take the job, yet B's local count stays at one.

## Who can answer?

- **Each daemon** could check local activation and selection alongside its
  own observations. Local permissions suffice and nothing needs forwarding.
  It could suggest a local candidate or warn about a local mismatch even
  offline. It cannot tell B's operator whether A is available.
- **The project root** could compare advertisements from both installations
  against one revision of the job and its workflow. Operators could ask the
  root for the same candidate list from either device. This requires new
  permissions and forwarding. A disconnected replica could still show
  local evidence but could lose the project answer.

For a project-wide answer, use the root. Keep local beats local. Advertise
only what the root needs to evaluate a candidate.

## What would an installation advertise?

Bind a stable runtime ULID within a project UID to an authenticated reporter,
an authorized execution actor and an adapter family. Let the operator who
controls the installation activate it and explicitly select job UIDs.
Implicit matching by adapter would include B even though its operator
never selected the nightly job. An executor label describes a preference.

On each refresh, the installation would confirm its activation, selections
and local execution policy for the current job and referenced workflow
definition event UIDs. Include a candidate only when both definitions pass
[replica policy](../reference/cron.md#adapter-responsibilities) and the
adapter supports the job. A definition or policy change requires fresh
confirmation. Keep credentials, paths and checkout details local.

## Who can change the answer?

Require project read access to inspect candidates. A project administrator
would authorize each reporter for its runtime and execution actor. Only that
reporter could refresh or withdraw its advertisement. Reporting grants no
right to change activation or execute as another actor. Revoking the binding
or project access invalidates affected reports immediately at the root.

For direct spokes, verify the enrolled account and project scope against the
reporter grant. For [relays](federation.md), require negotiated forwarding
that authenticates each hop and preserves the original reporter, actor and
origin. The root checks the grant and acknowledges the report. A relay
cannot substitute its identity or renew a cached report. Reject stale or
reordered refreshes, including those sent before withdrawal or revocation.
Unsupported paths leave gaps in coverage.

## When can the UI say none?

Show each confirmed candidate with its execution actor and runtime ID.
Mark the list incomplete if other installations could qualify. Suggest
confirmed candidates even then, but warn that **no runtime is eligible**
only when the project explicitly requires every potential executor to
participate and the root can account for all of them at the current
revision. Require a current confirmation or explicit exclusion for each installation. Enrollment and a history of heartbeats cannot establish that rule.

Use the local heartbeat baseline of three intervals since the last fresh
report, with immediate expiry on stop. Assume B has confirmed its exclusion.

| What happens to A? | What the operator can conclude |
| --- | --- |
| A refreshes and passes policy. | Show A and its execution actor as a candidate. |
| The root accepts A’s stop or withdrawal. | With exhaustive coverage, the set is empty. Otherwise eligibility is unknown. |
| A loses contact and expires. | Remove A from suggestions. Silence leaves eligibility unknown unless every executor must hold a fresh root acknowledgement to qualify and coverage is complete. |
| The root restarts and loses its inventory. | Eligibility stays unknown until the root can establish coverage again. |

An occurrence claim identifies a winner for one occurrence only. Advertising
does not claim work. Before launch, adapters must still check live policy
and obtain acceptance of a fresh `running` observation.

## Decisions before implementation

Agree on ownership, selection, participation and expiry before defining
forwarding, routes or UI changes. Volatile advertisements require fresh
reports after restart. Durable records could retain selections and withdrawals
but would need revocation and recovery rules and could never extend liveness
on restore. Storage remains open. Any persistence requires a separate
approved design and explicit migration consent.
