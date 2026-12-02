# Compatibility in 1.x

From 1.0.0, every 1.x release keeps what a 1.0 installation, script or
integration relies on. This page lists what is covered, what is not, and
how a change is announced (D-108).

## What stays compatible

| Surface | What is kept | Guarded by |
|---|---|---|
| Configuration (`version: 1`) | Every key, both forms of a route (`[ops]` and `{channels, events}`), every value format and value a 1.0 file may use; a 1.0 file loads with the same meaning | [central file and supervisor files](../internal/daemon/testdata/compat/config/) loaded by the real loader |
| Control socket, protocol `1` | Command names, the tier each needs (never raised), the arguments a 1.0 client sends, error codes, every member of every result | [commands](../internal/daemon/testdata/compat/commands.txt), [requests](../internal/daemon/testdata/compat/requests.jsonl), [results](../internal/daemon/testdata/compat/results/) sent to the real daemon |
| `-json` output | The result of the command, as above; `config show` too | [config-show.json](../internal/daemon/testdata/compat/config-show.json) |
| Webhook payload (`payload_version: 1`) | Every member of the body and of the event, event types, their module and severity, source types, the attribute keys of each event and their JSON types | [payload.json](../internal/core/notify/testdata/compat/payload.json), [event-types.txt](../internal/modules/supervisor/testdata/compat/event-types.txt), [supervisor](../internal/modules/supervisor/testdata/compat/event-attributes.json) and [core](../internal/daemon/testdata/compat/core-event-attributes.json) attributes |
| Audit log | The record and head format, file names `audit.jsonl`, `audit.jsonl.1` to `.4` and `audit_head.json`, actor kinds, results, integrity states and reasons; every 1.x verifies and continues a 1.0 chain | a 1.0 log, [plain](../internal/core/audit/testdata/compat/audit/) and [rotated](../internal/core/audit/testdata/compat/audit-rotated/) |
| Command line | Command names and their flags (`sentinelctl`, `sentineld`), exit codes `0` success, `1` failure or invalid configuration, `2` usage, `3` undecided validation | [sentinelctl](../cmd/sentinelctl/testdata/compat/cli.txt), [sentineld](../cmd/sentineld/testdata/compat/cli.txt) |
| Paths | `/etc/sentinel/sentinel.yaml`, the default socket `/run/sentinel/sentinel.sock` and state directory `/var/lib/sentinel`, the files the deb, rpm and apk packages install | `TestCompatDefaultPaths`, `task package-verify` |

Each "guarded by" sample is a frozen 1.0 input or output. Its test runs it
through the real code and compares shapes: a member removed, renamed or of
another JSON type fails; a member added passes.

## What may change in 1.x

- Text written for people: messages, the usage text, the layout of
  `sentinelctl` tables, log lines and their fields, problem texts.
- The Go API, `pkg/` included.
- State files under `state_dir` other than the audit log: a new release
  migrates them forward; going back to an older release is not supported.
- The layout of the release tarball beyond the binaries.

## What a release may add

A minor release may add configuration keys, accepted values, commands,
arguments, result members, event types, attributes, flags and audit
record members. Clients must therefore:

- Ignore unknown members in socket results, `-json` output, webhook
  payloads and the audit records they read. `sentinelctl` does: a 1.0
  `sentinelctl` works against a later 1.x `sentineld`.
- Send only what the daemon knows. Requests stay strict: an argument
  added in 1.y is refused (`bad_request`) by a `sentineld` older than 1.y.
  Use a `sentinelctl` no newer than the daemon, or the same release.
- Write configuration for the oldest release that reads it. Configuration
  stays strict (unknown keys are refused, D-008): a key added in 1.y is
  refused by an older `sentineld`. From 1.1, the reference entry of each
  new key names the release that added it.

The size limits stay as they are: a reply of at most 16 MiB, a webhook
event of at most 16 KiB with its attributes dropped first
([Content and limits](notifications.md#content-and-limits)). A member a
release adds counts toward them; a release that adds one keeps the 1.0
members of a reply or event within them.

`sentineld` itself verifies the audit log strictly: a record must hold
exactly the members its release knows. A member added to records in 1.y
is read by 1.y and every later release; an older `sentineld` refuses
such a record. After a downgrade over the same `state_dir`, the older
release may therefore find the chain broken. `sentinelctl status` reports
it, and the event `audit_integrity_broken` reaches the channels
`notifications.core` routes it to. Every action that needs an audit
record is then refused: `operate` and `admin` requests, and the
supervisor's own actions, so no process service starts, no unit is
restarted and no job runs (`blocked`, `audit_unavailable` in
`sentinelctl supervisor status`). Recover as for any broken chain ([Audit
log](operations.md#audit-log)): keep the files, move them out of the state
directory and restart; sentineld starts a new chain.

## Removing or changing something

A removal, a rename or a narrowing (a value no longer accepted, a tier
raised, a member's type changed) waits for 2.0, and comes after:

1. A deprecation in a minor release, announced under `Deprecated` in the
   [CHANGELOG](../CHANGELOG.md), with what to use instead.
2. A warning wherever it is used: `sentinelctl validate`, the log at
   start and at reload, and the reload result for configuration; one line
   on stderr for a command or flag, so that stdout and `-json` stay
   parseable.
3. At least six months and at least one minor release between the
   deprecation and the removal.

A change needed to fix a vulnerability may break compatibility in a 1.x
release. The CHANGELOG says so under `Security`, with what breaks and
what to do.

Nothing is deprecated today.

## For contributors

A failing `TestCompat*` test means a stable surface broke. Change the code,
not the sample, unless the change is planned for 2.0. An addition may be
added to a sample by hand, so that later releases keep it; the tests never
write the samples. A new command, event type, flag or configuration key
gets a line or a member in the matching sample in the same pull request.
