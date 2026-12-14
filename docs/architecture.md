# Architecture

## The shape of the thing

snowdeploy is a reconciler, not a supervisor. It does not keep services
running — systemd does that. It makes the running state match a Git branch,
one service at a time, and records what happened.

The load-bearing decision is **merge-first**: the daemon never applies a change
it has not first merged into the configuration repository's default branch.
That inverts the usual deploy tool. Rather than acting and then recording, it
proposes, waits for the repository's own required checks, merges, and only then
touches the host. A red check means the host was never involved.

## Packages

| Package | Responsibility |
| --- | --- |
| `internal/manifest` | The manifest schema, strict parsing, and both halves of the safety model: what a manifest may say, and what a rendered unit may contain. |
| `internal/journal` | The append-only SQLite deploy record. A finished entry is a receipt and is immutable. |
| `internal/registry` | Polls container registries for the digest a tag currently resolves to. A failed poll keeps the previous answer. |
| `internal/gitops` | Two halves: a local mirror of the merged branch (`repo.go`), and the GitHub App pull-request flow (`github.go`). |
| `internal/reconcile` | Render a template into a unit, validate the render, write it, restart, probe. |
| `internal/deploy` | The state machine that sequences all of the above, including auto-rollback. |
| `internal/api` | The JSON API, the SSE stream, authentication, and the Prometheus surface. |
| `internal/config` | Loads and validates the one configuration file. |
| `web` | The built single-page app, embedded. |

Dependencies point one way. `deploy` consumes `gitops`, `reconcile`, and
`journal` through interfaces it declares itself, so every dependency can be
faked in a test without a network, a registry, or a container runtime.

## The state machine

```
        ┌──────────────────────────────────────────────┐
        │                                              │
   detected → pr-open → checks → merged → reconciling → probing
                          │                                │
                          │ checks red                     │ probe red
                          ▼                                ▼
                        failed                        rolled-back
                                                    (or failed, if the
                                                     rollback also fails)
```

Only `healthy`, `rolled-back`, and `failed` are terminal, and those three
constants live in `internal/journal` — `internal/deploy` aliases them, so a
live event and a stored receipt can never disagree about what "healthy" means.

Each transition writes the journal's detail column and publishes an event.
Subscribers (the web UI, the CLI, the metrics recorder) see the same stream.

### What happens when the probe fails

1. The restore target is re-applied, returning the host to the digest that
   was running. The target is settled when the run reaches the front of the
   queue: main's manifest as it stands then, pinned to the digest the host
   actually runs. It is neither the bytes frozen at click time, which would
   undo whatever merged while the run queued, nor blindly main's pin, which
   after a rollback whose revert never landed is the digest that failed.
2. A revert pull request puts that manifest on the default branch, so the
   branch describes what runs. It is retried with bounded backoff.
3. The receipt records `rolled-back`, with the original failure and the revert
   outcome both in its detail.

If step 1 fails too, the receipt is `failed` and carries both errors. Nothing
is retried silently and nothing is hidden: there is no alert transport, so the
journal, the event stream, and the metrics are the whole notification path.

Some runs have nothing to go back to, and finish `failed` without a rollback,
pointing at Converge, exactly as a failed converge does. That is the case when
main already pins the target and the running digest cannot be read, and when
the host already ran the target digest before the run: the unit it ran under
is recorded nowhere. When the running digest cannot be read and the run is
about to move main's pin, the pin stands in for it.

### What happens when the daemon stops mid-deploy

Every run lives under the daemon's lifetime context, so a shutdown cancels an
apply in progress. That cancellation is not a failed probe and is not rolled
back: the rollback would run on the same dead context, write the old unit
file, and then fail every restart, leaving the unit, the container and main
naming three different things. The run instead finishes `failed`, says it was
interrupted, and leaves the host for a converge to bring to what main pins.

The listeners get 15 s to drain. `http.Server.Shutdown` waits for every active
request, and an event stream never finishes by itself: the page keeps one open
for as long as it is up. So the API listener's shutdown hook ends every stream,
cleanly, as the drain begins. A run the stop interrupts still writes its
receipt, but its last frame usually finds the streams already closed: the page
shows the receipt on its next 30 s refresh, and a CLI following the run
reports that the stream ended before a terminal state. A listener that still
has not drained when the grace runs out makes the daemon exit 1, naming that
listener.

A run the process never got to finish at all is closed out at the next start.
If its row carries a merge commit, main already pins its digest — re-running
the deploy would be refused as already at that digest — so the receipt points
at Converge rather than at a re-run.

### When the journal itself cannot be written

The journal is the record, not the control: a write that fails must not decide
what happens to the host. Every failed write is logged. A receipt is retried a
few times, since an unwritten one leaves the service reading as mid-deploy
until the next start. After a merge the run carries on to the apply even if the
merge commit could not be recorded, because main already pins the new digest.
Before a merge it is the other way round: a proposal the journal could not
record is closed and the run fails, so no pull request is left that nothing
tracks.

## The safety model, and where it is enforced

The manifest checks (`Manifest.Validate`) constrain what an operator can write,
and keep every manifest string on the one unit line its template writes it
into: no control characters, no trailing backslash, a `name` limited to
`[a-z0-9-]`, and (in `Repo.Manifest`) a `name` equal to the manifest's file
name. A manifest value therefore cannot add a key, a section, or a
continuation of its own.

The rendered checks (`ValidateRendered`) are deny rules over the rendered
text, with continuation lines joined: no privileged container, no public
listener, no unpinned image. They catch a careless template, which a clean
manifest alone would not. They are not a unit parser and do not contain a
hostile template — templates are trusted, reviewed with the same care as code,
and legitimately set keys such as `ExecStartPre=`, `User=`, `UserNS=` and
their own `Volume=` and `PublishPort=` lines.

`reconcile.Applier.Apply` runs them in this order:

```
Validate(manifest) → Render → ValidateRendered → WriteUnit → Restart → Probe
```

The ordering is the control. `ValidateRendered` precedes `WriteUnit`, so a
refused render never reaches the unit directory at all — and the test that
proves this asserts the fake systemd recorded *no* write, not merely that an
error was returned.

## Concurrency

One deploy per service at a time, enforced by a per-service channel used as a
mutex. A second request for the same service queues; requests for different
services proceed in parallel. `Deploy` and `Rollback` return as soon as the
journal entry exists, so an HTTP request never blocks for the length of a
deploy; the work continues under the daemon's lifetime context, not the
request's.

## Deadlines

A run lives under the daemon's lifetime context, which ends only at shutdown,
so every call to a peer that could accept a connection and then stall carries
its own deadline: one mirror sync (token mint, fetch and reset, held under the
mirror's write lock), opening or closing a proposal, the whole check-and-merge
wait, and each repository's registry resolve. A stalled peer costs one bounded
call, not the merge queue or the poll loop.

## Drift

A periodic reconciler compares each service's running image digest against its
merged manifest and publishes a per-service gauge. Drift is expected after a
manual intervention and after a rollback whose revert pull request has not
landed yet — it is information, not an error, and it is deliberately not
self-healing: silently re-applying a manifest over something a human did by
hand would destroy the evidence of why they did it.
