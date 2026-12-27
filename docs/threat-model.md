# Threat model

Status: written 2026-10-06, reviewed at the end of Phase 3c (2026-11-16)
and at the end of the security review of Phase 3e-6 (2026-12-15), which
added the release chain (T-23 to T-28).
Each mitigation names the decision or the phase that delivers it. A phase
not reached yet (4a to 4f, 5) marks a planned mitigation; the
status of every phase is in [PLAN.md §7](../PLAN.md#7-phases). Review this
document at the end of every phase that adds an external integration or an
enforcement path. The operator's summary of what is in place today is
[security.md](security.md).

## 1. Scope and assumptions

In scope: `sentineld`, `sentinelctl`, their configuration, state, audit
and transaction files, the control socket, and every integration:
systemd, supervised processes, cron jobs, HTTP checks, the journal,
webhooks, nftables, iptables, blocklists, CrowdSec LAPI, Docker/Podman
sockets, the Kubernetes API and future WAF/proxy sources.

Assumptions:

- The kernel, init system, package manager and root account of the host
  are trusted. An attacker with root can defeat every control below; the
  goal then is *evidence* (audit chain, off-host logs), not prevention.
- Operators who can edit `/etc/sentinel` are administrators.
- External systems (CrowdSec, container runtimes, Kubernetes, remote
  feeds, webhook receivers) may be compromised or return malformed data.

## 2. Assets

| Asset | Why it matters |
|---|---|
| Host reachability (firewall state) | Lockout means loss of management; a wrong accept or drop means exposure or outage |
| Cluster network policy | Workload isolation or outage |
| Supervised services and jobs | Availability; commands run as configured users |
| Secrets in the environment (webhook tokens, LAPI key, kube tokens) | Lateral access to other systems |
| Configuration | Defines commands executed as root and network policy |
| State, transactions, backups | Drive rollback and restart-loop protection |
| Audit log | Accountability and forensic evidence |
| Control socket | Entry point for operate/admin actions |

## 3. Actors

| Actor | Capability |
|---|---|
| Local unprivileged user | Can run `sentinelctl` if in the socket group; can create files in world-writable directories (`/tmp`); can write journal entries |
| Member of `daemon.socket_group` | `read` tier on the socket |
| Operator (`access.operator_group`) | `operate` tier |
| Administrator (root, `access.admin_group`) | `admin` tier; edits configuration |
| Compromised supervised process or container | Runs as its configured user; controls its own output, labels and exit codes |
| Compromised CrowdSec LAPI or feed | Can send arbitrary decisions or entries |
| Compromised Kubernetes credentials holder or cluster component | Can alter API responses within its RBAC |
| Network attacker | Can reach HTTP checks, webhooks, remote LAPI and remote feeds in transit |
| Malicious webhook receiver | Receives event payloads |
| Holder of the maintainer's GitHub account | Creates `v*` tags and approves the release jobs: signs a release with the project's identity |
| Compromised build tool, Go module, action or runner | Runs inside a CI job with that job's token; in the release `build` job, shapes the files that get signed |
| Whoever serves a download (mirror, proxy, copied file) | Can replace a release file before it is installed as root |

## 4. Trust boundaries

```
           ┌────────── host (root) ───────────────────────────────────────────────┐
 user ──▶ [B1 control socket, SO_PEERCRED, tiers] ──▶ sentineld (root)            │
           │      ▲ config files [B2 ownership/mode check]                        │
           │      │ state/audit/tx files [B3 os.Root, O_NOFOLLOW, 0600]           │
           │      ├──▶ child processes  [B4 execve, sh only for script:, creds]   │
           │      ├──▶ systemd, private socket      [B11 root only, bounded]      │
           │      ├──▶ journal, read and write [B12 fixed argv, uid on output]    │
           │      ├──▶ nft / iptables-restore       [B5 owned objects only]       │
           │      ├──▶ Docker/Podman socket         [B6 GET-only gate]            │
           └──────┼───────────────────────────────────────────────────────────────┘
                  ├──▶ Kubernetes API   [B7 TLS, GET-only gate, RBAC review]
                  ├──▶ CrowdSec LAPI    [B8 API key, origin filter, caps]
                  ├──▶ webhook receivers [B9 TLS, redaction]
                  └──▶ HTTP check targets / remote feeds [B10 size limits, TLS]
```

B12: program output is read back only from entries journald recorded
under sentineld's uid; a systemd service's logs are read by unit and
hold whatever its processes wrote (T-21, T-22). B5 to B8 and the remote
feeds belong to the firewall and its integrations (Phase 4).

The code reaches a host through a second path, outside the diagram:

```
 tag v* ─▶ build (repository code, tools) ─▶ sign ─▶ publish draft ─▶ maintainer publishes
                [B13 release workflow]                                        │
 host: download ─▶ [B14 cosign identity, checksum] ─▶ package manager ─▶ package scripts (root)
```

B13: only repository admins create `v*` tags, which are never moved or
deleted; `sign` and `publish draft` check out nothing, run no repository
code and wait for the maintainer's approval (D-103, D-114, T-23, T-24).
B14: the operator verifies `checksums.txt`'s signature for this workflow
and tag, then the file's checksum, before installing as root (T-25,
T-26).

## 5. Privileges required per feature

| Feature | Privilege | Notes |
|---|---|---|
| systemd services, read | root: systemd's private socket admits root only (the system bus, open to anyone, would also let anyone send sentineld signals) | D-093, D-094 |
| systemd restart | root: `RestartUnit` over the same private socket, mode `fail` (D-095); armed by `modules.supervisor.systemd_restart`; an automatic restart also needs the service's `recovery`, an operator's `supervisor restart` does not | R-001 |
| Process services and jobs with `user:` | root (`setuid`, `setgid`) | D-084 |
| Memory limit | reads `/proc/<pid>` of the process it started, through a handle bound to that process | D-090 |
| Reading logs (`supervisor logs`) | `journalctl` run as uid 65534 (`nobody`) with group `systemd-journal` | D-099 |
| Program output to the journal | journald's native socket, as sentineld | D-100 |
| nftables read (`list`) | `CAP_NET_ADMIN` | even listing the ruleset needs it; Phase 4a |
| nftables check and commit | `CAP_NET_ADMIN` | Phase 4b |
| iptables read and write | `CAP_NET_ADMIN` (and `CAP_NET_RAW` for some modules) | lock file `/run/xtables.lock`; Phase 4f |
| Docker or rootful Podman socket | socket group or root | **root-equivalent**: anyone who can talk to the socket can start a privileged container; Phase 4d |
| Kubernetes | RBAC of the configured identity | kubeconfig may grant cluster-admin; Sentinel reports over-privilege; Phase 4d |
| CrowdSec decisions | bouncer API key | read decisions only; Phase 4c |
| CrowdSec alerts | machine credentials | can also *write* alerts and decisions; opt-in; Phase 4c |

`read_only` mode still needs read privileges (for example `CAP_NET_ADMIN`
to list nftables): in that mode Sentinel only reads, and the gates of
ADR-0004 enforce it.

## 6. Threats and mitigations

| ID | Threat | Impact | Mitigations | Residual risk |
|---|---|---|---|---|
| T-01 | Sentinel runs as root; any bug is a root bug | Host compromise | Two runtime dependencies (ADR-0013); no implicit shell: `command:` runs through `execve`, and only an explicit `script:` runs as `<shell> -c` (D-005); disabled modules are not constructed (ADR-0001, ADR-0015); gosec in the linter with every rule on, each remaining suppression naming its rule and reason (3e-6); a fuzz target for every parser of untrusted input, run every night (D-104); an independent audit of the privileged code before v0.4.0, its high and medium findings fixed (D-109); package scripts that never start sentineld and refuse an unsafe `/etc/sentinel` or `/var/lib/sentinel` (D-102; on Alpine apk reports the refusal and installs anyway) | Inherent; the unit has no sandboxing, because supervised processes would inherit it (D-102, R-002, B-048); documented |
| T-02 | YAML compromise (write to `/etc/sentinel`) | Root command execution through process services and jobs; arbitrary firewall policy | Configuration files, module directories and every parent refused unless owned by root or the daemon user and not writable by group or others (D-070, 2a, like sshd `StrictModes`; a parent writable by others only with the sticky bit); only the central file configures the core and arms enforcing modules (ADR-0015 rule 1); process services and jobs run only with the central `modules.supervisor.processes` (D-084 (1)), and systemd units are restarted only with the central `modules.supervisor.systemd_restart` (D-095); the program, every directory on its path and every link to it must be owned by root or sentineld and not writable by group or others (a parent writable by others only with the sticky bit), checked at validation and at every launch (D-086); every reload audited: its intent with the running digest, an applied reload with the old and new digests (D-078) | Root-owned configuration edited by root is trusted by design |
| T-03 | Unix socket abuse | Unauthorised restart or stop, firewall apply | World-writable `socket_mode` refused; socket group and mode applied at bind (D-076, 2c-2); tiers `read`, `operate`, `admin` from `SO_PEERCRED` and `SO_PEERGROUPS` (ADR-0012, D-076); request size limits and deadlines; per-user connection limits; every operate/admin request audited before it runs, with the validated name of the service it acts on (D-077, D-089); denials audited within a budget shared by all users, so they cannot push the records of actions out of the log (D-120); supervisor operator commands take only a service name and cannot override `enabled: false`, the central switches or the recovery budget (D-089) | Members of `admin_group` are root-equivalent by definition |
| T-04 | Command injection | Root execution | `execve` with argv, absolute paths, no `$PATH` (D-005); `script:` is the operator's own shell text from the configuration, run as one argument of `<shell> -c`, and nothing from a request, an event or a program's output is ever added to it; `journalctl` runs with a fixed argv chosen from configured names only (D-099); nft/iptables payloads through stdin in structured form, argv built only by gates (ADR-0004, ADR-0006, Phase 4); rule fields validated by `netspec` and strict enums; comments in a restricted charset; labels, annotations and decision fields never interpolated into commands | Bugs in the parsers of `nft` and `iptables` |
| T-05 | Firewall lockout | Loss of management access | Defaults `enabled: false`, `read_only`, `dry_run: true`; plan and fingerprint; protected access including the caller's SSH source; `safety_timeout` automatic rollback; rollback at start-up for an expired pending transaction; a drop is final but a Sentinel accept is not, and this is documented (ADR-0003, ADR-0005, Phases 4a, 4b) | Host or daemon dying during the confirmation window before restart; out-of-band console recommended |
| T-06 | Webhook secret leakage | Third-party access | Secrets only from the environment (D-006); redaction in logs, events, errors and `config show` (2a to 2c); an `http` webhook warns; redirects never followed (D-072); no secrets in state or audit (ADR-0011) | The receiver is trusted with event content |
| T-07 | State file tampering | Reset restart-loop protection, fake a pending transaction, unpin a backend | Files `0600` in `0750` or `0700` directories owned by the daemon user; ownership and mode checked after open; strict validation and quarantine (D-015, 2b); audit head comparison at start-up (ADR-0011, 2c-3a) | Root can rewrite; detection through the audit chain and off-host logs |
| T-08 | Rollback or backup tampering | Rollback installs attacker rules | Backup SHA-256 recorded in the transaction metadata and the audit; restore validates the hash and owned-objects-only content; restore uses the renderer, not a raw replay (ADR-0006, ADR-0011, Phase 4b) | Root can rewrite both |
| T-09 | CrowdSec LAPI compromise | Mass blocking (DoS), allowlisted addresses targeted | Origin allowlist; scope and type filter; Sentinel allowlist and protected access subtracted; caps on active decisions; rate-of-change circuit breaker; fail-static; audit with provenance (ADR-0008, Phase 4c) | Blocking of addresses outside the allowlist, within the caps |
| T-10 | kubeconfig and tokens | Cluster changed with Sentinel's identity | Read from file at use, never logged or persisted; redacted errors; GET-only gate in `read_only`; RBAC self-review flags over-privilege; example read-only Role and ClusterRole; enforcement opt-in (ADR-0010, Phase 4e) | Over-privileged credentials supplied by the operator |
| T-11 | Container socket with elevated privileges | Docker or Podman socket is root | Opt-in; GET-only gate; the socket never exposed over the control socket; documented as root-equivalent; no container actions before an explicit later phase (ADR-0009, Phase 4d) | A Sentinel compromise means runtime control when enabled |
| T-12 | Race conditions in firewall changes (concurrent Sentinel operations, Docker or firewalld changing rules between plan and apply) | Wrong or partial state | One firewall lock (mutex and `flock`); one atomic backend transaction per change; plan fingerprint checked again under the lock; post-apply verification; owned objects only (ADR-0005, ADR-0006, Phase 4b) | iptables: IPv4 and IPv6 not atomic together (ADR-0007) |
| T-13 | TOCTOU on files (configuration, output files, state) | Writes redirected, wrong content read | Operations relative to `os.Root` handles; `O_NOFOLLOW` and `O_EXCL` temporary files; atomic rename (2b); ownership checked on the opened file, not before (D-070, 2a; output files 3b-1) | Paths outside Sentinel's directories chosen by the operator (output files) |
| T-14 | Symlink attacks (output files, state directory, `/tmp`) | Overwrite arbitrary files as root | Output files opened with `O_NOFOLLOW`, created with an explicit mode, refused when they have more than one hard link or sit in a directory writable by others without the sticky bit (3b-1); state through `os.Root` | Paths chosen by the operator |
| T-15 | Privilege escalation through supervised processes, the environment or the socket | Unprivileged to root | Children get only the configured environment (never sentineld's), plus a default `PATH` when it sets none, `/dev/null` as stdin and no supplementary groups when sentineld runs as root; their own session, process group and `Pdeathsig` (D-120); absolute paths, no `$PATH` lookup (D-084, 3b-1); child output masked in the log and the journal with the configuration's secrets and the children's environment values except `PATH` (D-086, D-100); a later run kills what a killed sentineld left in a recorded group, identified by pgid, session, start time and boot (D-086); socket tiers | Processes configured with `user: root`; a child of the program that leaves its group (`setsid`) escapes the stop; under the packaged systemd unit what is left once sentineld has ended, or was killed, gets `SIGKILL` (`KillMode=mixed`, D-118); no `NoNewPrivileges` or capability limits from the unit (D-102, B-048) |
| T-16 | Audit integrity | Hiding actions | Hash chain and head file checked at start-up, fsync of every record, privileged requests refused while the chain is broken (D-077, 2c-3a); every record logged at `info`, so it reaches the journal under systemd unless `log.level` is above `info`; audit events routable to webhooks through `notifications.core`; integrity reported, never repaired automatically (ADR-0011) | Root can rewrite local copies |
| T-17 | Remote blocklist poisoning | Blocking legitimate users | HTTPS only, explicit configuration, checksum or signature, size limits, fail-static, change-ratio breaker, allowlists (ADR-0008, Phase 4c) | Compromised signer |
| T-18 | Untrusted strings in events (CrowdSec scenarios, labels, HTTP bodies) | Log or terminal injection, a confused webhook consumer | Control characters stripped, length limits, attribute schema and size cap at the bus (ADR-0002, 2b); JSON encoding only | The parsing of downstream consumers |
| T-19 | Resource exhaustion (huge lists, event floods, slow APIs, cron runs piling up, a supervised process that eats the host's memory) | Daemon unresponsive; host out of memory | Size caps (configuration 4 MiB, state, response bodies), bounded queues (including `sentineld`'s own log queue: 4096 records or 4 MiB, dropping new records when full), timeouts on external calls; per-user connection rate on the socket (D-077); program output to the log or the journal cut at 4 KiB, each stream (stdout, stderr) of each launch limited to 100 lines per second with bursts of 1000 (3b-1); set size limits (Phase 4); a job's runs bounded by `concurrency_policy`, `settings.max_concurrent_runs` and `timeout` (D-097, D-098); `limits.memory` stops a supervised process whose leader is over its limit, sampled every 5 s from `/proc` through a handle bound to that process (never another at a reused pid), and recovery bounds the restarts (D-090); a sample that cannot be read never reads as zero; memory-stop audit writes waited for at most 5 s even if stuck in the kernel | Default tuning; the memory limit is sampled, not a ceiling: a fast allocation or a process's children go past it (cgroups post-MVP, D-021); `file` output has no size limit, rate limit or rotation, so a program can fill its file system; a job with `on_shutdown: wait` that does not end holds a stop, restart or upgrade of sentineld for up to its `timeout` (at most 24h; a second signal ends the wait, D-119); a stalled audit write outside memory stops can block its caller past the timeout |
| T-20 | Silent degradation (a feature assumed to work but not active) | False sense of security | `unsupported`, `unavailable` and `permission_denied` shown in status and events; planned features fail loudly; dropped journal lines counted in status (D-100), dropped log records too (`log_records_dropped`, D-106), a process's lost output file shown in its status when it ends; NetworkPolicy never reported as enforced from heuristics and a Sentinel accept never presented as guaranteed (Phase 4) | A fallback from the journal to the log, and a job's lost output, are reported only in the log |
| T-21 | Service logs read for an operator (`supervisor logs`, D-099) | A local user or a service writes the journal or an output file: terminal sequences for the operator, a flood, input for a program sentineld runs. An operator-tier peer reads secrets or other files, or passes options | Names only pick configured sources, so no request text reaches an argv or a path; fixed `journalctl` path and options, as uid 65534 (`nobody`) with group `systemd-journal`; output bounded and redacted before any cut; terminal sequences quoted by the CLI; output files refused when they are links, hard-linked or writable by others; tier `operate`, audited (3c-5a) | A secret removed from the configuration, shorter than 4 bytes or split by the 4 KiB line cut shows in older lines; a systemd service's logs are read by unit and hold whatever its processes wrote |
| T-22 | Program output written to the journal (D-100) | A supervised program writes text meant to add journal fields or pass for another program's output; a local user writes entries naming a service; journald stops reading | Every field in the protocol's binary form, so a line is one value; names `[A-Z][A-Z0-9_]`; reads match sentineld's `_UID`, which journald sets from the sender's credentials, and `_TRANSPORT=journal`; a run id kept only in its exact form; sends do not block (`MSG_DONTWAIT`): a full socket is retried for at most 20 ms per line, then the line is dropped and counted, and a congested stream stops waiting; `MESSAGE` cut to 4087 bytes so it reads back (3c-5b) | A program supervised as root can forge fields under uid 0; the fallback to the logger shares its bounded queue and drops records if it fills; delivery is best effort |
| T-23 | Forged or moved release tag | A release built from code that never went through review, or a known release replaced | Rulesets: `v*` tags created only by repository admins, never moved or deleted; `main` only through a pull request with `ci-ok`, no bypass; `check-release-tag.sh` refuses a tag that is not `vX.Y.Z`, a checkout that differs from the tag, a commit not on `main` or carrying a second tag (D-103, D-104 (4)); `sign` and `publish draft` wait for the maintainer's approval in the environment `release`, which administrators cannot bypass (D-115) | The tagged commit's own `release.yml` runs, so its checks stop mistakes; whoever holds the maintainer's account can sign a release (D-103 (6)); two-factor authentication is required |
| T-24 | Compromised workflow, action or runner | Malicious files signed with the project's identity; a release published at once | Actions pinned by commit SHA and limited to GitHub's own and an allowlist by the organisation; each job's token least-privilege; workflow lint (actionlint, zizmor); `build` has only `contents: read`; `sign` and `publish draft` check out nothing, take the files as data and use cosign's release binary checked by SHA-256 (D-103); `sign` accepts only the twelve files of the tag (D-114), `publish draft` only files that match the list it verifies; `sign` and `publish draft` run only after the maintainer approves the run (D-115); the workflow creates a draft, which the maintainer checks before publishing it | A build tool, Go module or runner compromised while `build` runs shapes the files that are signed: the signature vouches for the workflow and the tag, not for the build (D-103 (8)); an independent second build compared before signing is B-124. Once approved, `publish draft` holds `contents: write`: if that job or its runner is compromised, it can publish the release at once instead of a draft |
| T-25 | Release file replaced on its way to the host | An attacker's package installed as root | `checksums.txt` signed keyless with cosign and checked against the exact workflow and tag identity, then the file's checksum; build provenance for every file; packages carry no signature of their own and are verified through the list ([install](install.md#verify-a-release), D-102, D-103) | An operator who skips the check; a CI snapshot's checksum says the file is what CI built, not who built it |
| T-26 | Package scripts run as root on install, upgrade and removal | Host changed by the package; a restart into a configuration the new version refuses | The scripts never start sentineld, refuse an unsafe `/etc/sentinel` or `/var/lib/sentinel` and keep configuration, state and the audit log (D-102); `task package-verify` allows only those scripts, no other RPM scriptlet or trigger and no other DEB control member (D-114); an upgrade of a running sentineld skips the restart, leaves the old one running and says so when the new binary refuses the configuration; when it cannot decide (an unset variable, a timeout) it restarts as before (D-107); `task test-upgrade` rehearses the upgrade from the last release before each tag | apk installs even when a script refuses, and sentineld then refuses the unsafe path at start (D-102); checks against a package crafted to pass `package-verify` are B-125 |
| T-27 | Downgrade, or state left by another version | Restart-loop protection or the audit chain silently reset | A state file of a newer schema, or of an older one with no migration, is refused and left untouched, so the module that owns it does not start (D-015); a corrupt one is moved aside and the module starts fresh; the audit reader is strict, so an older release may report a record a newer one wrote as a broken chain, and then refuses privileged requests until an operator acts, rather than skipping the record (D-108 (2)) | A downgrade is not supported, and its two failures are separate. A state file the older version cannot read stops the supervisor until a state file it can read is put back, or the file is moved aside and the restart history lost. An audit record it cannot read breaks the chain and blocks privileged commands until the audit files are dealt with ([operations](operations.md#audit-log)) |
| T-28 | Compromised dependency or toolchain | Malicious code in the root binary | Two runtime dependencies (ADR-0013) checked by `go.sum`; the Go release fixed in `go.mod` (D-112); development tools pinned by version; govulncheck in CI, Dependabot, CodeQL; the build reproducible and checked by building twice in CI (D-104 (5)) | A malicious release of a pinned dependency or of Go itself builds reproducibly too; dependency updates rely on review |

## 7. Security invariants

Invariants 4 to 7 hold in every release today; 1 to 3 bind the firewall
from Phase 4.

1. `read_only` never produces a mutating command or request (allowlisted
   argv and HTTP verbs; ADR-0004).
2. Sentinel never runs `flush ruleset`, never deletes or flushes a table,
   chain or set it does not own, and never edits Docker, firewalld,
   netavark, kube-proxy or CrowdSec objects.
3. No enforcement without: effective mode `enforce`, a fresh plan, an
   audit intent record, a backup.
4. Secrets are never written to state, audit, events or plans, and
   sentineld's own log records mask them. Masking matches known values of
   at least 4 bytes, so a shorter secret can show in configuration
   problems and logs. The output of supervised programs is masked the same
   way before it reaches the log or the journal, except literal secrets in
   `args` or `script`, a value cut by the 4 KiB line limit, and `file`
   output (D-086, D-100).
5. Errors and degradations are reported, never swallowed: in status, as
   events, in command answers or in the log, depending on the failure.
   From Phase 4, every provider failure shows in status and as an event.
6. Sentinel never creates, edits, enables or disables systemd units. The
   systemd adapter calls `LoadUnit`, `Properties.Get` and `RestartUnit`
   only (D-094, D-095).
7. Enabling a planned module or using a planned feature is rejected, not
   ignored. A planned module may be listed disabled; its directory is not
   read.

## 8. Non-goals

- Protecting against a malicious root user on the same host.
- Acting as an IDS, WAF or detection engine (CrowdSec and WAFs do that).
- Guaranteeing traffic isolation that the firewall backend, container
  runtime or CNI does not provide.
