# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.5.1] - 2026-12-27

Preview: the new candidate for 1.0 (D-116), with the fixes from two security
audits of v0.5.0 (D-120). The configuration is stricter (below): when it is
refused, a package upgrade prints the errors and leaves the previous
sentineld running. This version, and not v0.5.0, runs for 14 days on two
hosts before v1.0.0 (Phase 3e-7).

### Changed

- The audit records of denied requests share a budget: 100 at once, then one
  a minute, for all users together. A denial past it is only logged, and the
  next one recorded counts those left out (`not_recorded`). Allowed requests
  are always recorded.
- Configuration: a webhook URL with a port and no host, a 1xx code in
  `success_status_codes`, a quoted `"yes"`, `"no"`, `"on"` or `"off"` as a
  boolean, and a YAML alias as a key (`? *name`) are refused; they were
  accepted. Aliases as values still work.
- On Linux each supervised program leads its own session.

### Fixed

- A user with access to the socket could repeat denied requests until the
  audit log had rotated the records of real actions away.
- A supervised program could enter the process group of another one of the
  same user and keep it from being started again.
- A webhook that answered `101 Switching Protocols` blocked its channel for
  ever, past its `timeout`.
- A slow client could leave no time to record its denied request.
- Without `daemon.socket_group` the control socket took the group of a setgid
  directory, whose members could then read the status (B-071).
- A webhook URL written `HTTP://` gave no warning about plain HTTP.
- Lines dropped by the rate limit at the end of a program's output are
  reported.
- The cleanup of a process group no longer fails when an unrelated process
  ends while it is read.
- A channel's invalid `method` taken from the environment is masked in the
  error.
- `sentinelctl` escapes terminal control characters with `-json` and in a
  peer's error code (B-069).

### Documentation

- A changed `tls.ca_file` of a webhook needs a restart; variables in `script`
  become code; supplementary groups when sentineld is not root; shutdown time
  with waiting jobs, the core without modules, and `enable`/`disable` on jobs
  in the manual pages.

## [0.5.0] - 2026-12-23

Preview: the candidate for 1.0 (D-116). Jobs that sentineld waits for at
shutdown, a stop order in which no program waits for another, and the low
findings of the audit of the privileged code. This version, and not
v0.4.0, runs for 14 days on two hosts before v1.0.0 (Phase 3e-7).

### Added

- `on_shutdown: wait` for jobs: a stop, restart or upgrade of sentineld
  lets the job's active run end, at most for its `timeout`, before it
  stops. Meanwhile everything else goes on, `sentinelctl status`
  (`shutdown_waiting` in JSON) and `systemctl status` name the job, and
  systemd is asked for the time. A second signal ends the wait. The
  default is `stop`, as before (D-119).

### Changed

- The roadmap ends at Remote: Phase 6+, the candidate Monitor module and
  their open questions are removed from PLAN and the docs (D-117).
- A reload that changes nothing now reports a module that may still run
  because it did not stop: it answers `partial` and names the module;
  before, it answered ok (D-116).
- The packaged systemd unit sets `KillMode=mixed`: `systemctl stop` and
  `restart` signal sentineld only, which stops each program with its own
  `stop_signal`; before, every program also got `SIGTERM` from systemd. If
  sentineld itself is killed, systemd now ends the programs with `SIGKILL`
  at once (D-118).

### Fixed

- At shutdown, a service being stopped for its memory limit no longer holds
  back the stop of the other services and of the job runs, which could then
  be killed without time to end (D-118).
- A reload to `processes: false` stops the job runs together with the
  services; a slow service could use up the time of the runs (D-118).
- A reload that changes nothing starts an enabled module that is down,
  because its start failed or the reload's time was over; it answered ok
  and left the module down (B-097).
- Under `concurrency_policy: replace` the program and the output file of
  the new run are checked before the active run is stopped; it was stopped
  also when no new one could start (B-096).
- A process that ends by itself while sentineld stops is recorded once; its
  output could be closed twice and its result overwritten (B-098).
- A process whose group cannot be recorded at launch is killed also when it
  left its group; the launch could wait for it forever, and the kill could
  come after its number was free for another group (B-100).
- `service_recovery_exhausted` is published also when an operator's restart
  of a systemd service is refused just as the last attempt is used (B-101).

## [0.4.0] - 2026-12-16

Preview: hardening and the security review before 1.0 (Phase 3e-1 to
3e-6). Stricter configuration checks with line numbers, a check of the
configuration before a package upgrade restarts sentineld, the
compatibility promise for 1.x with its tests, and the fixes from an
independent audit of the privileged code. This is the version that runs
for 14 days on two hosts before v1.0.0 (Phase 3e-7).

### Added

- Nightly fuzzing in CI (`fuzz.yml`), and a fuzz target for the central
  configuration file up to its semantic checks (Phase 3e-1, D-104).
- `task lint-docs`: dashes, links and anchors, in `task check` and CI; CI
  also builds twice and compares every artifact (`task reproduce`).
- Configuration problems and warnings about a value name its line
  (`line N:`), in the central file and the supervisor's switches too
  (Phase 3e-2, D-105).
- `validate` reads the CA bundle (`tls.ca_file`) of every enabled
  notification channel, as sentineld does at start.
- A warning for each process service or job that would run as root
  because it has no `user`; `user: root` silences it.
- `sentinelctl status` shows `log records dropped: N`, and `core.status`
  carries `log_records_dropped` (Phase 3e-3, D-106).
- Manual pages `sentineld(8)` and `sentinelctl(8)`, shipped in the
  packages and tarballs (Phase 3e-4, D-107).
- Example profile `linux-server` (`examples/linux-server/` in the
  tarball, `/usr/share/doc/sentinel-watchdog/examples/linux-server/` in
  the packages): enables the supervisor without `systemd_restart`,
  observes `systemd-journald` and a local HTTP check, and runs one
  hourly `df -P /` job as `nobody`.
- [Compatibility in
  1.x](https://github.com/sentinel-watchdog/sentinel-watchdog/blob/main/docs/compatibility.md):
  what stays compatible from 1.0.0 (configuration, socket protocol,
  `-json`, webhook payload, audit log, command line, exit codes, paths),
  what may change, and the deprecation policy; each guarantee is tested
  against frozen 1.0 samples (Phase 3e-5, D-108).
- `task test-upgrade`: the upgrade from a published release, downloaded
  and verified with cosign, to the snapshot packages, on a disposable
  Debian or Rocky VM, with a process service, a job and audit records
  from the old version (Phase 3e-6e, D-115).
- The [threat
  model](https://github.com/sentinel-watchdog/sentinel-watchdog/blob/main/docs/threat-model.md)
  covers the release chain: tags, the release workflow, downloads, package
  scripts, downgrades and dependencies (T-23 to T-28).

### Changed

- `task fuzz` runs every target even when one fails. ShellCheck is pinned
  and checked by SHA-256; CI runs zizmor with the auditor persona.
- **Stricter configuration** (D-105): a file v0.3.x accepted may now be
  refused. `/` is refused as `daemon.socket`, `daemon.state_dir`,
  `tls.ca_file` and an output `file`; header values may not hold control
  characters other than TAB; two headers whose names differ only in case,
  and channel URL ports outside 1 to 65535, are refused. Run `sentinelctl
  validate` before upgrading.
- sentineld refuses to start when the socket's lock file
  (`<socket>.lock`) gives group or others any permission: `chmod 600` it.
- sentineld logs through a bounded queue (4096 records or 4 MiB): a log
  destination that stops reading no longer blocks it. Records that do not
  fit are dropped and counted, and one warning says how many once the
  destination reads again; the audit log itself never goes through it.
- For an operate or admin command, the answer and the audit outcome are
  written at the same time: the outcome may reach the audit log just
  after the client has its answer.
- `sentineld -version` exits 1 when it cannot write its output.
- Upgrading a running `sentineld` package checks the configuration
  against the new binary with an empty environment (`env -i`) before
  restarting: if the new version refuses it (exit `1`), the upgrade
  succeeds without restarting, and the previous `sentineld` keeps
  running.
- `sentineld -validate` and `sentinelctl validate` exit `3`, not `1`,
  when the only problems are unset `${VARIABLE}` references or when the
  result cannot be written; `sentinelctl validate` handles `SIGPIPE` and
  exits `3` rather than dying when stdout is closed.
- `sentinelctl` (and any client of `pkg/api`) ignores members it does not
  know in a response, so it keeps working with a later 1.x `sentineld`;
  an error response without a `code` is refused. Requests stay strict.
- The VM matrix of `task test-vm` runs on Incus: `tests/vm/` defines it
  with OpenTofu and cloud-init, and `task vm-up` and `task vm-down` start
  and remove its VMs on a Linux machine or on a host reached over ssh. The
  Vagrantfile and the tasks `vm` and `vm-ssh-config` are removed, and
  openSUSE Leap 16.0 replaces Leap 15; Rocky 8 has no VM for now, as its
  boot loader does not start on Incus (D-111).

### Fixed

- The manual page of `sentinelctl` says that `supervisor restart` also
  restarts a systemd service and `supervisor reset` also renews the
  budget of a systemd service with `recovery`.
- The Rocky 10 VM of the matrix boots with `clearcpuid=user_shstk`, added
  by `task vm-up`: without it, it crashed every hour or two on an AMD host
  (B-091).
- `task test-vm` and `task test-package` use the `HOST` and `SSH_CONFIG`
  given on the command line even when the shell already exports them;
  before, an exported `HOST` won over the command line and sent the root
  tests to another machine. `tests/tasks/env_test.sh` checks the tasks
  that pass such variables.
- The release gate refuses a commit with any second tag, annotated or
  lightweight (D-103).
- A test of the job clock that failed at random.
- A reload did not report the new configuration's warnings in its
  result or log.
- A memory stop waits for its audit records at most 5 s each, even when
  a write is stuck in the kernel (B-021).
- A process adopted after an operator's action or a reload that had
  already ended is reported as ended, never as recovered or running
  (B-022).
- A command that finished near its deadline could lose its answer when
  the audit outcome was slow (B-044).
- A read-only `audit` request no longer holds the audit files while it
  reads up to 50 MiB, so it cannot make the outcome of an operate command
  wait past its deadline and mark the audit log broken (D-109).
- At shutdown, `sentineld` waits within its budget for the audit outcomes
  of commands that have already answered (B-063, D-109). If an outcome is
  not confirmed in time, the stop reports an error and keeps the locks.
  If an outcome could not be recorded while stopping, the stop reports an
  error and keeps the locks too. An outcome refused because the log is
  closing marks the log broken.
- The stop reports an error when the audit log broke while stopping, so
  `sentineld` exits with status 1.
- The stop no longer reports "connections still open at the deadline
  were cut" unless a connection was cut.
- The control socket no longer stops serving for good when accepting a
  connection fails for a moment (for example, out of file descriptors):
  it retries after a pause that grows to 1 s, and logs a warning (D-109).
- `sentinelctl audit` no longer fails because an older audit file is
  unreadable when the newer files hold enough records.
- `sentinelctl` usage did not show that `reload` takes `-json`.
- A closed stderr or stdout no longer kills sentineld with SIGPIPE.
- Relative links in the shipped `README.md` and `CHANGELOG.md` now point
  to the repository on `main`, and `task lint-docs` rejects relative
  links (other than `#anchor`) in those two files.
- `socket_mode: "0000"` was read as the default 0660; it is now refused
  (the owner needs read and write) (Phase 3e-6b, D-110).
- A reload no longer keeps a module's old setting when only its spelling
  changed (`007` and `7` were taken as equal), or when an alias used as a
  key points elsewhere.
- `sentinelctl config show` masks an environment value that appears in a
  shown header (User-Agent) or in the host of a channel URL.
- The last directory of a trusted path (configuration, state, socket, CA
  bundle, program, output file) must be owned by root or by sentineld's
  user, like the directories before it: owned by another user, it could be
  swapped for a link or a FIFO while sentineld opened it.
- A configuration problem about a path no longer suggests its cleaned
  form, which could show an environment value that the problem masks.
- A process service or job whose `user` or `group` has an id in
  `/etc/passwd` or `/etc/group` that is not a decimal number (such as
  `-1` or `+5`) no longer runs as root: the account is refused (Phase
  3e-6c, D-113).
- At shutdown, job runs and process services are stopped together: a job
  slow to stop no longer leaves the services only the `SIGKILL` at the
  deadline. At shutdown and with `processes: false`, a job run still
  alive just before the deadline gets `SIGKILL` and is reported
  `canceled`, instead of being left running.
- The supervisor's stop now ends a little before `sentineld` gives up on
  it (a quarter of its share of `daemon.shutdown_timeout`, one second at
  most), so its last `SIGKILL` and its state are written in time.
- Errors about a launch (program missing or not trusted, output file that
  cannot be opened, a start that fails) are masked with the
  configuration's secrets and the program's `environment` values, as its
  output lines are, also when a reload changed the secrets meanwhile.
- A configuration secret that overlaps a value of a program's
  `environment` is masked whole in its output; masking one first could
  leave part of the other in the log and the journal.

### Security

- Built with Go 1.27.5, which fixes four vulnerabilities of the standard
  library that `govulncheck` finds reachable: GO-2026-7038
  (`encoding/json`), GO-2026-7049 and GO-2026-7051 (`net/http`),
  GO-2026-7052 (`net/http/httputil`, `net/http/internal/http2`); `go.mod`
  now names the exact Go release (D-112).
- The release workflow signs `checksums.txt` only when it lists exactly
  the twelve files a tag `vX.Y.Z` must have: a build that drops, adds or
  renames a file, or a tag of another form, is refused before signing
  (Phase 3e-6d, D-114).
- `task package-verify` refuses an RPM with a scriptlet other than the
  four of the package scripts (`%pretrans`, `%verifyscript`, a program
  without a body ...), with triggers or file triggers, and a DEB with a
  control member other than `control`, `md5sums`, `conffiles` and the four
  maintainer scripts; `task test-package-verify` tests it on small built
  packages, in CI.
- gosec runs with every rule, file inclusion (G304) included, and every
  remaining suppression names its rule and reason; golangci-lint refuses a
  `//nolint` without a linter or a reason (Phase 3e-6e, D-115).
- Signing and publishing a release each wait for the maintainer's
  approval (the environment `release` has a required reviewer, which
  administrators cannot bypass), so nothing is signed or published before
  the maintainer approves the run (Phase 3e-6, D-115).

## [0.3.1] - 2026-11-24

Preview: packaging and the release pipeline (Phase 3d). The first release
with files: tarballs and DEB, RPM and APK packages for amd64 and arm64,
with signed checksums, SBOMs and build provenance. How sentineld and
sentinelctl behave has not changed since v0.3.0.

### Added

- Packages (Phase 3d-1, D-102): `task snapshot` builds DEB, RPM and APK
  packages for amd64 and arm64 beside the tarballs. They install the
  binaries in `/usr/bin`, the systemd unit `sentineld.service` (deb, rpm)
  or an OpenRC script (apk), a minimal `/etc/sentinel/sentinel.yaml` kept
  on upgrade, and create the group `sentinel` and `/var/lib/sentinel`.
  Installing never enables or starts sentineld; an upgrade restarts it
  only if it runs; removal stops and disables it, and never deletes the
  state or the audit log. Installing over an `/etc/sentinel` or
  `/var/lib/sentinel` that is a symlink, not owned by root or writable by
  others is refused. On Alpine apk only reports
  that refusal, or a stop that fails before a removal, and goes on: stop
  sentineld before removing the package. Packages are not signed. On Alpine, the OpenRC
  script runs sentineld under `supervise-daemon`; `start` returns once
  sentineld answers and fails otherwise.
- The packaged unit runs sentineld as root without sandboxing: supervised
  processes and jobs would inherit every restriction (Q-001 answered,
  R-001 and R-002 rewritten; evaluation in B-048).
- Package tests: `task test-package-scripts`, `task package-verify` (both
  in CI), `task package-lint`, `task reproduce` and the VM lifecycle
  `task package-pair` + `task test-package`.
- Release workflow (Phase 3d-2, D-103): a tag `vX.Y.Z` on `main` builds
  the packages and creates a draft GitHub Release with `checksums.txt`
  signed keyless (cosign) and build provenance for it and every file it
  lists. The jobs that sign and publish run no repository code.
- [docs/install.md](https://github.com/sentinel-watchdog/sentinel-watchdog/blob/main/docs/install.md): verify a release, install, upgrade
  and remove on each distribution.

### Changed

- Snapshot artifacts are named with the package version instead of
  `<git describe>-snapshot`: the tag on a tagged, clean tree, otherwise
  the next patch with `-pre<commits since the tag>`.

### Fixed

- Snapshot tarballs were not always reproducible: they listed the two
  binaries in the order their parallel builds finished. Builds now run
  one at a time.

## [0.3.0] - 2026-11-17

Preview: the Supervisor's systemd services, cron jobs and logs (Phase
3c): units observed and restarted within the recovery budget, jobs on a
cron schedule across daylight saving time, `supervisor logs`, program
output in the journal, end-to-end tests on the VM matrix and a pass over
the documentation. Tag only: no packages or published binaries until
Phase 3d.

### Added

- systemd services (Phase 3c-1, D-093): a service with `unit:` observes
  an existing systemd `.service` unit over systemd's private socket
  (root only, no bus daemon). `failed`,
  `inactive`, missing, masked or broken units fail; a unit in transition
  for longer than `transition_grace` (default 90 s) fails as `unit_stuck`;
  a unit started again since the last active check, by systemd or by
  hand, is one failed check (`unit_restarted`) and is counted. A read
  that cannot reach systemd, or cannot read its answer, decides nothing
  and is logged, so the same configuration is valid on hosts without
  systemd, where these services show `unavailable`. `sentinelctl
  supervisor status` shows the unit and its state; `disable` and `enable`
  apply; `start` and `stop` are refused. Example:
  `configs/supervisor/systemd.yaml`.
- Restarts of systemd services (Phase 3c-2, D-095): a systemd service
  with a `recovery` mapping is restarted when its incident opens, once
  `modules.supervisor.systemd_restart: true` arms it, within the recovery
  budget of process services (attempts per window, delay and backoff,
  exhaustion, cooldown); a restart is `RestartUnit` in mode `fail`, never
  replacing a queued job, audited before it is sent, its job read back
  until it ends or `restart_timeout` (default 2 min, 1 to 15 min) passes;
  the incident closes after `stable_after`. Restarts by systemd itself
  are counted apart and reported once per window by the new event
  `service_flapping` (warning) when they reach `max_attempts` in
  `window`, also for units only observed. The restart baseline is saved
  in the state file with the boot id, so restarts while sentineld was
  down are seen and a reboot is not one. Two names of one unit are
  refused at runtime (`unit_alias`). `sentinelctl supervisor restart`
  and `reset` apply to systemd services; status shows their recovery.
- Dependency `github.com/godbus/dbus/v5` v5.2.4 (D-094), confined to
  `internal/platform/systemd` by the architecture test; ADR-0013 gains
  criterion 7 (a stated net benefit over the standard-library or process
  alternative).
- Cron run times (Phase 3c-3, D-096): `cronexpr.Schedule.Next` returns
  the next run in a time zone. Across daylight saving time an hour field
  starting with `*` follows elapsed time, any other hour is a fixed local
  time that runs once after a gap and once in an overlap. This follows
  cronie except that only the hour field decides (cronie also looks at
  the minute), several times skipped by one gap run once together, and changes of more than
  three hours follow the same rules.
- Cron jobs (Phase 3c-4a, D-097): `jobs:` in the supervisor's files runs
  programs on a schedule in a time zone (`timezone`, default
  `daemon.timezone`), behind `modules.supervisor.processes: true`, with
  the program keys of process services and a `timeout` (default 1 h). A
  slot runs if launched within a minute of its time; later ones, after
  downtime or a forward clock jump, are missed and counted; a slot is
  never run twice, whatever the clock does (a watermark more than a day
  ahead of the clock, after a clock wrong forward, is reset at the next
  reload or start). One run at a time: a slot
  while a run is active is skipped. Every launch is audited
  (`supervisor.job_run`) and saved before it starts; each run ends with
  `job_succeeded`, `job_failed` or `job_timeout`. Runs survive reloads,
  are stopped at shutdown and by `processes: false`, and a crash's runs
  are cleaned up and reported `abandoned` at the next start.
  `sentinelctl supervisor list|status` show jobs. Example:
  `configs/supervisor/jobs.yaml`. `allow`, `replace`, `run_once` and
  jobs' `enable`/`disable` are refused as planned (3c-4b). The API's
  `supervisor.list` and `supervisor.status` results gain `jobs`
  (`services` unchanged); `config.ModuleConfig` carries
  `daemon.timezone`.
- Cron jobs, completion (Phase 3c-4b, D-098): `concurrency_policy: allow`
  lets runs overlap up to `settings.max_concurrent_runs` (default 32,
  1-256, module-wide, changed without a restart); `replace` stops the active
  runs, waits for their ends and launches, audited first, reporting the old
  run as `job_failed` with `failure: replaced`; `missed_runs: run_once`
  runs the latest missed slot once after a downtime or a forward clock jump
  (audit `trigger: catch_up`), waiting at most until the next regular slot
  when it cannot start. `sentinelctl supervisor disable` and `enable` apply
  to jobs: persisted, active runs finish, `enabled: false` wins. `status`
  adds `concurrency_policy`, `missed_runs`, `catch_up_pending`, the reason
  `runs_full` and the module's `max_concurrent_runs`. A launch given up
  because programs were disarmed is now audited `canceled`, no longer
  `not_armed`.
- Service logs (Phase 3c-5a, D-099): `sentinelctl supervisor logs <name>
  [-n N]` shows the recent output of a systemd service, from the journal, or
  of a process service or job with `file` output, from the tail of its file:
  at most 1000 lines and 256 KiB, redacted, with terminal sequences quoted.
  Tier `operate`, audited (ADR-0012 amended). `journalctl` runs from a fixed
  path with fixed options, as uid 65534 (`nobody`) with the group
  `systemd-journal`. An
  answer says when lines may be missing, and a journal that cannot be read is
  `unavailable`, never an empty log.
- Program output in the journal (Phase 3c-5b, D-100): under systemd, each
  line of `log` output is a journal entry of its own, with
  `SENTINEL_SOURCE`, `SENTINEL_STREAM`, a job's `SENTINEL_RUN_ID` and
  `SYSLOG_IDENTIFIER=sentineld/<name>`, sent to journald's socket. A full
  socket is retried for at most 20 ms per line, then the line is dropped;
  any other send error falls back to sentineld's log, which can block as
  before. `supervisor logs` reads it back by name, matching
  sentineld's uid, which no other user can forge, and shows each job line's
  run id. Lines a full journal refused are counted in `supervisor status`
  (`output_dropped`). Without systemd, `log` output stays in sentineld's log
  and `supervisor logs` answers `unavailable` for it.
- A warning when a value likely to be a secret is under 4 bytes, too short
  to be masked: from `${NAME}`, or under a sensitive key in `environment` or
  a notification header (D-099).

### Changed

- Documentation pass (Phase 3c-6b, D-101): every document checked against
  the code and rewritten to one standard.
  Historical documents and the checklists of finished phases moved to
  `docs/archive/`. The operator documents, `docs/security.md` and the
  threat model describe the core and the supervisor at the end of Phase
  3c (B-023). `docs/supervisor.md` is one restructured reference, with the
  keys, limits and codes that were missing. `docs/architecture.md` holds
  the single table of packages; `PLAN.md` links to it and to the decision
  log. Contributor rules (branches, commits, labels) live in
  `CONTRIBUTING.md`.
- Under systemd, `log` output of supervised programs no longer goes through
  sentineld's own log: it reaches the journal as separate entries, also with
  `daemon.log.format: json` (D-100). `journalctl -u sentineld` still shows
  it, under `sentineld/<name>`.
- `supervisor logs` counts the encoded size of every line, run id included,
  against its 256 KiB bound (D-100).
- A cron expression that can never run (`0 0 30 2 *`) is refused by the
  parser (D-096).
- The VM matrix of `task test-vm` (`tests/vm/Vagrantfile`) has ten
  distributions: the oldest supported releases (Debian 12, Ubuntu 22.04,
  Rocky 8) and Alpine 3.22, a host without systemd, are added (D-093).
- The root integration tests run sentineld against real systemd units end
  to end (Phase 3c-6a): a failed unit restarted within its budget and
  audited, left alone while `systemd_restart` is false, restarted by an
  operator, and reported as flapping when systemd keeps restarting it; and
  a cron job's runs are checked against their events, audit records and
  `supervisor status` (D-101).
- The supervisor's state file is schema 3 (D-093): files of schema 1 and
  2 are migrated at the first start; v0.1.0 and v0.2.0 refuse the new
  file instead of treating it as corrupt.
- Agent tooling is personal (D-091): `.gitignore` excludes `.agents/`,
  `.claude/skills/`, `.claude/commands/` and `.claude/agents/`, and
  `docs/development-workflow.md` states the rules any tool follows
  instead of `codex exec` / `claude -p` recipes.
- The review template `docs/agents/review.md` also covers a review of
  existing code: the caller names a diff or the files and packages in
  scope, and files such as the checks' output are read as evidence.

### Fixed

- An operator command sent as soon as the previous one answered is no longer
  refused as "another supervisor action or a reload is in progress": an
  action that is done now gives its slot back before it answers (B-045).
- Each line of a multi-line secret (a private key in `environment`) is masked
  on its own: `log` output is redacted line by line, so the whole value never
  matched and its lines reached sentineld's log (D-099).
- An output file that is a symbolic link to a file in its own directory is
  refused, as documented; `os.Root` follows such a link despite `O_NOFOLLOW`
  (D-099).
- One sentineld per state directory: a lock `sentineld.lock` in
  `daemon.state_dir` refuses a second daemon with another socket, which
  shared the audit chain, module state and process-group records (D-092).
- The executor no longer signals a process group once its leader is
  reaped: while the output drained, the group's number could name another
  group (D-092).
- A data race in a process's log output when the log destination stayed
  blocked for 4 s (two drain timeouts of 2 s).
- A process that `SIGKILL` ends at a reload's deadline is replaced
  instead of blocked until restart (D-092).
- Numeric group ids (`socket_group`, `access`) are used as ids, as
  documented; ids that do not fit are refused by `validate` (D-092).
- A failed start no longer prints values expanded from `${VARIABLE}`.
- Webhooks ignore `HTTP_PROXY` and `HTTPS_PROXY`, as HTTP checks do (D-092).
- A scalar `notifications:` route no longer hides the problems after it.
- The fuzz target's own check no longer rejects `cooldown: 0s` (D-013).

## [0.2.0] - 2026-10-27

Preview: the Supervisor's process services (Phase 3b): executor,
recovery, service-level reload, operator commands and a memory limit.
Tag only: no packages or published binaries until Phase 3d.

### Added

- Phase 3b-6 (D-090): **memory limit** of process services.
  `limits.memory` (1 MiB to 1024 TiB) is enforced: the leader's resident
  memory is sampled from `/proc` every 5 s, through a handle bound to that
  process so a reused pid is never sampled; above the limit the whole
  group is stopped with `stop_signal` and `stop_timeout`, the failure is
  `memory_limit` (`service_failed` carries `rss_bytes` and `limit_bytes`)
  and recovery restarts it within its budget. The stop is audited as
  `supervisor.stop` (`trigger: memory_limit`), intent first but not held
  back by a broken audit log, and keeps its `stop_timeout` across a
  reload, an operator's command or shutdown. A sample that cannot be read
  never reads as zero: the process keeps running and status shows memory
  `UNKNOWN`. Any other limit key is refused, as is `limits` on an http
  service; where processes cannot be sampled (outside Linux) a service
  with a limit is not started (`unsupported`). `supervisor status` shows
  the last sample against the limit. `executor.LeaderRSS` and
  `executor.ErrGone` are new.
- Phase 3b-5 (D-089): **operator commands**. `sentinelctl supervisor
  start|stop|restart|enable|disable|reset <name>` (tier `operate`):
  `stop` holds a process service stopped, `disable` takes any service out
  of supervision; both are persisted and survive reloads and restarts.
  `enabled: false` on a service (new key, both types) wins over them.
  A launch with an open incident goes through the recovery budget, and
  `restart` stops nothing when it is spent; `reset` renews it, and
  `cooldown: 0` now means exhausted until `reset`. A command answers
  within 2 s; a longer stop goes on under its own `stop_timeout`. Audit
  records of commands that act on a named object carry the validated
  name as `target` (`api.Command.TargetsName`), and `sentinelctl audit`
  shows it; the request's correlation id links the module's own records.
  New protocol code `conflict`; `supervisor status` shows who disabled or
  stopped a service.
- Phase 3b-4 (D-088): **service-level reload**. A module may implement
  `module.Reconfigurer` and take a new configuration in place; the
  supervisor does: a reload stops and starts only the services whose
  definition changed, and unchanged processes keep their pid, incident
  and budget. A route change restarts nothing; a change of
  `daemon.timezone` no longer restarts the supervisor. `sentinelctl
  reload` and the audit record list `reconfigured` modules. A service
  that does not stop for a reload keeps running and its new definition
  waits (`blocked`, `reload_stop_failed`) until sentineld restarts; a
  reload applied in part is retried by the next one.
- Phase 3b-3 (D-087): **recovery of process services**. A process that
  ends without being asked to, or cannot be started, is started again at
  most `recovery.max_attempts` times in `window` (default 5 in 10 min),
  after `delay` growing to `max_delay` (`backoff: exponential` or
  `fixed`), then `exhausted` until `cooldown` (default 10 min) renews the
  budget. Attempts are saved before each launch and survive restarts and
  reloads; `stable_after` closes the incident. Every automatic launch is
  recorded in the audit log before and after (`supervisor.start`,
  `supervisor.restart`, `supervisor.cleanup`, actor `daemon`); a launch
  that cannot be recorded or saved is `blocked`, never run unaudited. A
  corrupt state file starts the processes with their budgets spent and
  publishes `daemon_error`. New events `service_restarted` (warning) and
  `service_recovery_exhausted` (critical); `supervisor status` shows
  restarts, attempts, the next attempt, the cooldown and why a launch is
  blocked. `module.Runtime` gains `Audit` and `Fault`.
- Phase 3b-2 (D-086): **process services** in the supervisor. A service
  with `command` (or `script` and `shell`) is started by sentineld once
  `modules.supervisor.processes: true` is set in the central file, with
  its `user`/`group`, `working_dir`, `environment` (nothing of
  sentineld's own, plus a default `PATH`), `output` (`log`, `discard` or
  a file), `stop_signal`, `stop_timeout` and `startup_grace`. A crash is
  one `service_failed`; there is no automatic restart yet (3b-3). The
  program and every directory and link on its way must be trusted.
  Process groups are recorded in the state file, and what a killed
  sentineld left in them is killed at the next start. `sentinelctl
  supervisor status` shows the phase, pid, uptime, starts and last exit.
- `state.LoadMigrating` migrates a module's state file from older schema
  versions; the supervisor's file moves to schema 2 (v0.1.0 refuses it).
- `module.Runtime.Secrets` (from `Config.Secrets`) gives a module the
  secrets of the configuration it was configured from, to mask text from
  outside the module, such as a child's output, in one pass with its own.
- Phase 3b-1 (D-084): `internal/platform/executor` runs a program with an
  explicit environment, working directory and identity, in its own
  process group with a parent-death signal; stops the group with a signal
  and then SIGKILL; kills what is left of a group whose leader exits;
  bounds output (line length, rate) and opens output files like trusted
  files. `internal/platform/privilege` resolves users and groups (numeric
  ids never looked up) and reads capabilities. `task test-vm HOST=…` runs
  the root integration tests (`tests/integration/`) on a VM.
- D-084 records the plan of Phase 3b; the argv-allowlist runner moves to
  Phase 3c.

### Changed

- Process services are restarted by default (3b-3): a service without
  `recovery` gets the D-084 defaults instead of staying down after its
  first exit. The cleanup of a group a previous run left is retried every
  `max_delay` instead of keeping the service down until sentineld restarts.
- `redact.Text` finds every secret in the original text and masks the
  union of what they cover: a secret that overlaps another is no longer
  partly left after the other is replaced.
- `fstrust.Resolve` no longer cleans its input lexically: `link/..` goes
  back from where the link leads, as the kernel resolves it.
- D-085: the VM test matrix of `task test-vm` grows to six distributions
  (Debian 13, Ubuntu 24.04 and 26.04, Rocky 9 and 10, openSUSE Leap 15),
  defined in `tests/vm/Vagrantfile` so every contributor can run it;
  supported targets unchanged.
- `task lint` and `task fmt` run golangci-lint at the version CI pins
  (`go run …@GOLANGCI_LINT_VERSION`) instead of the copy installed on the
  machine, so local lint finds what CI finds.
- golangci-lint 2.15.0 (was 2.14.0) in the Taskfile, CI and the dev
  container (B-019); two daemon tests now check the result of the audit
  record they wait for.

## [0.1.0] - 2026-10-19

Preview: the core (Phases 2a-2c) and the Supervisor's HTTP checks
(Phase 3a). Tag only: no packages or published binaries until Phase 3d.

### Added

- Phase 3a-5 (D-083): `core.events` and `sentinelctl events [-n N]`
  show the last events (up to 256, newest first), kept in memory by the
  log subscriber across reloads, with the count of events lost to a full
  queue. Tier read: events carry no secrets, which a test checks for the
  supervisor's URL, headers and body.
- Phase 3a-4, part 2: sentineld registers the supervisor with its HTTP
  checker (`modules.supervisor.enabled: true` now works).
  - `sentinelctl supervisor list` and `sentinelctl supervisor status
    [name]` (tier read), as tables or `-json`; flags may follow the name.
  - docs/supervisor.md (keys, states, events, failure codes, state file,
    commands, troubleshooting); the configuration reference links to it.
  - `configs/supervisor/http.yaml`, shipped as
    `examples/supervisor/http.yaml` in the tarball.
- Phase 3a-4, part 1 (D-082): the supervisor's HTTP checker, still
  registered as planned until the CLI and docs of part 2.
  - Keys: `method`, `headers`, `body`, `success_status_codes`,
    `body_contains`, `follow_redirects`, `address` (connect to an IP
    while Host, SNI and the certificate follow the URL) and `tls`
    (`ca_file`, `server_name`, `min_version`, `insecure_skip_verify`).
  - Requests ignore the proxy environment, never reuse connections,
    follow redirects only within the origin, read at most 1 MiB of a body
    and report fixed failure codes, never error text. A cancelled check
    also ends a connection still in its TLS handshake.
  - The state digest covers the whole check: changing what is checked
    starts the service again from `unknown`.
  - `tlsconfig.LoadCA` failures match `ErrUnsafe`, `ErrInvalid` or
    `fs.ErrNotExist`; CA problems of the supervisor name no path.
- Phase 3a-3 (D-081): the supervisor module's core,
  `internal/modules/supervisor`, still registered as planned until its
  HTTP checker (3a-4).
  - Schema: `settings` and `services`, with safe defaults and every
    problem reported with file and line, no value quoted.
  - Checks: one loop per service, at most `max_concurrent_checks` at
    once; a check that ignores its timeout counts as `timeout` and keeps
    `Stop` waiting, never left behind.
  - Policy and events: N consecutive failures emit `service_failed` once,
    M successes emit `service_recovered` with the incident's id, routed
    by each service's `notifications`.
  - State: survives restarts, reconciled by definition digest; a failed
    save does not stop supervision.
  - Commands: `supervisor.list` and `supervisor.status` (tier read).
- Notification route problems name the entry by its position instead of
  quoting it (`channel 2 of the route is not a configured notification
  channel`): a channel name or event filter may come from the environment.
- Phase 3a-2 (D-080): modules can add commands to the control socket. A
  module declares them statically (`module.Commander`: name in its own
  namespace and tier, checked at registration) and its running instance
  handles them (`module.Handler`, required by `Configure` when commands
  are declared). A command of a module that is not running answers
  `unavailable`; stopping a module closes its commands and waits for
  those in flight; a panicking command is recovered, reported as
  `daemon_error` and answered `internal`.
- Phase 3a-1 (D-080): a module can report warnings for a configuration
  that is valid but risky (`module.Warner`); `validate` prints them and
  sentineld logs them with the loader's. A module's problems and warnings
  are redacted with the configuration's secrets before they are printed.
- Phase 2c-4 (D-079): `task snapshot` and a CI job build release-shaped
  artifacts without publishing them (tarballs for linux amd64 and
  arm64, `checksums.txt` and a CycloneDX SBOM per binary), reproducible
  from the commit and checked by `task snapshot-verify`. Under systemd
  (`Type=notify`) sentineld sends `READY=1` once started (status
  `degraded` when a module is not running, nothing when a signal cut the
  start short) and `STOPPING=1` at shutdown; it removes `NOTIFY_SOCKET`
  from its environment and ignores an invalid value. First
  `docs/operations.md` (install, systemd example, signals, reload, tiers,
  audit, troubleshooting), `docs/security.md` and a `docs/README.md`
  index.
- Phase 2c-3b reload (D-078): `sentinelctl reload` (tier `operate`) and
  SIGHUP reread the whole configuration; on any problem nothing changes
  and every problem is reported. Otherwise only the modules whose
  configuration changed restart, `log.level`, `access.*` and routes apply
  at once, a change of channels replaces the notification dispatcher
  (queued deliveries abandoned and counted), and keys bound at start-up
  (`socket`, `socket_mode`, `socket_group`, `state_dir`, `log.format`)
  keep their value with a warning. Each reload is audited with the old
  and new configuration digest (SHA-256 over the files read), announced
  by `config_reloaded` or `config_reload_failed`, and bounded by twice
  `daemon.shutdown_timeout`; `sentinelctl status` shows the digest and
  the last reload. A module may register its event types again when it
  restarts.
- Phase 2c-3a audit log (D-077): `internal/core/audit` appends one
  hash-chained JSON record per line to `<state_dir>/audit.jsonl` (synced,
  rotated 5 × 10 MiB) and checks the whole chain against
  `audit_head.json` at start-up; a broken chain is reported in status and
  by `audit_integrity_broken` and never repaired, and operate and admin
  requests are then refused. The control socket records every operate or
  admin request before it runs (fail closed), denials included, with the
  peer's uid, gid and pid, and limits connections per user (root keeps
  the last slot). `sentinelctl audit [-n N]` shows the last records; each
  record is also logged for the journal.
- Shared editor settings and a dev container: `.vscode/settings.json` and
  `extensions.json`, `.zed/settings.json`, `.devcontainer/` (Go 1.27,
  golangci-lint and task at the CI versions, normal user) usable on any
  Docker context, and `task dev-shell` for a Linux shell with a copy of
  the sources on a local or remote engine.
- Phase 2c-2 control socket (D-076): protocol v1 in `pkg/api` (one JSON
  line each way, strict and fuzzed decoder, tiers declared per command),
  `internal/core/transport` (socket file with a lock, safe stale-socket
  removal, bounded requests, responses, time and connections),
  `internal/core/authz` (tiers from kernel peer credentials,
  `SO_PEERCRED` + `SO_PEERGROUPS`), `sentinelctl status`, `modules`,
  `events` (from Phase 3a) and `config show` with `-socket` and `-json`.
- Phase 2c-1 daemon tracer bullet (D-075): `sentineld` (`-config`,
  `-validate`, `-version`) starts the core (state directory, event bus,
  notification dispatcher, event log) and the enabled modules, isolates
  module failures and panics (`daemon_error`, never the panic value),
  stops within `daemon.shutdown_timeout` on SIGTERM/SIGINT and sets umask
  027; `sentinelctl version` and `sentinelctl validate [-all]`. Modules
  receive a `module.Runtime` (logger, clock, event emitter, state store)
  and may route their events with `module.Router`.
- Agent workflow (D-069): `AGENTS.md` as the single instruction file for
  any AI agent (`CLAUDE.md` imports it) with design principles applied
  the Go way (Go idioms, Clean Architecture through ADR-0015, SOLID,
  Clean Code, Pragmatic Programmer, KISS/YAGNI), guidelines for privileged code
  and GitHub workflows in `docs/guidelines/`, agent-neutral review, plan
  and implementation templates in `docs/agents/`,
  `docs/development-workflow.md` covering Claude Code and Codex alone,
  together or calling each other, `task fuzz`, shared
  `.claude/settings.json` denying credential reads and force pushes, PR
  template sections for privileged code and independent review.
- Phase 2b core: event model per ADR-0002 (`module`, `source`,
  `source_type`, `severity`, `correlation_id`, bounded attributes) with
  per-module event type registration and an in-process bus with bounded
  queues; per-module state files with quarantine and downgrade refusal
  under the checked state directory; notification dispatcher and webhook
  delivery (retries with backoff, no redirects, TLS, `repeat_interval`)
  with a versioned payload documented in `docs/notifications.md`; routes
  (`notifications.core`, D-072).
- Phase 2a core: `internal/core/config` loads the central `sentinel.yaml`
  (daemon, notifications, module switches) and one directory per enabled
  module, with ownership/mode checks on the pinned configuration
  directory and its parents (`os.Root`, D-070), strict decoding with line
  numbers, duplicate and merge keys rejected and size limits (D-071),
  `${VAR}` expansion and all problems reported at once; `internal/core/module` adds the module
  contract and registry; `internal/core/clock` an injectable clock with a
  fake; `internal/archtest` enforces the ADR-0015 dependency rules;
  `configs/sentinel.yaml` example. Hardened after a dual audit (Claude
  Code and Codex): environment values never appear in configuration
  problems or sensitive log groups, symbolic links may only name an entry
  of their own directory, every byte and directory entry is bounded,
  module factories are isolated at registration, cron steps cannot
  overflow; fuzz targets for every parser (`task fuzz`).
- Future-module discovery process (D-067): select the operator problem,
  service and scope before design/delivery; Monitor remains a candidate,
  with OpenObserve, Prometheus and Grafana integrations tracked in Q-018.
- Agent implications of contextual vulnerability triage research (2026-10-07);
  Q-017 and R-023 track evidence and correctness risks. Full commercial
  assessment and experiment belong to workspace coordination (D-066/D-068).
- Repository and CI security baseline (Phase 1): CI workflow (lint, tests
  on amd64 and arm64, Linux builds, govulncheck, workflow linting with
  actionlint and zizmor), CodeQL and OpenSSF Scorecard workflows,
  Dependabot with cooldown, `SECURITY.md`, `CONTRIBUTING.md`, `CODEOWNERS`,
  pull request and issue templates, `docs/development.md`, Taskfile tasks
  `test-linux` (local or remote Docker, sources streamed as tar),
  `lint-actions`, `labels`, `tidy-check`.
- Module architecture and configuration layout
  ([ADR-0015](https://github.com/sentinel-watchdog/sentinel-watchdog/blob/main/docs/adr/0015-modules-and-configuration-layout.md)): core,
  platform adapters and modules (supervisor, firewall, later remote and
  monitor); central `sentinel.yaml` with module switches and safety gates
  plus one configuration directory per module.
- Decision log moved to `docs/decisions.md` (D-063 module architecture,
  D-064 clean restart, D-065 roadmap and versioning).
- Three-project layout documented: core, design and website, with technical
  documentation owned by core and visual asset masters owned by design.
- Sentinel Watchdog logo: transparent PNG emblem for repository and tool
  avatars, with usage notes and generation prompt in `docs/branding.md`.
- Foundation verification refresh in `docs/project-audit.md` (2026-10-06).
- Phase 1 foundation (now the Phase 0 prototype, replaced in Phase 2 per D-064):
  - YAML configuration model (`version: 1`) with main file and `conf.d/`
    fragments, deterministic load order, strict unknown-key detection with
    line numbers, `${VARIABLE}` expansion, defaults and rigorous validation.
  - Cron expression parser used for configuration validation.
  - Structured logging with text, JSON and journald formats and secret
    redaction.
  - Public event, supervisor state and capability status model.
  - JSON state file with atomic writes, schema versioning, corruption
    quarantine and retention.
  - Taskfile, golangci-lint configuration, documentation and development
    plan.
- Phase 2 design baseline for the network and security features (documentation
  only, no runtime behaviour):
  - Project audit (`docs/project-audit.md`) with the collisions between
    supervision and the new domains.
  - Architecture Decision Records 0001 to 0014 (`docs/adr/`): modular
    monolith, generalised event model, observation vs enforcement modes,
    provider/capability model, backend-agnostic firewall service,
    nftables and iptables backends, blocklists and CrowdSec, container
    runtimes, Kubernetes, state/audit/transactions, control-plane
    authorization tiers, dependency policy, WAF providers.
  - Threat model (`docs/threat-model.md`).
  - Target architecture in `docs/architecture.md`; decisions, risks and
    open questions in `PLAN.md`; README feature table distinguishes
    implemented, scheduled and design-only features.
  - Roadmap as one numbered sequence (Phases 1 to 22) with a walking
    skeleton at Phase 5 and releases v0.1.0 (supervision) through v1.0.0
    (Kubernetes, WAF and iptables included).

### Changed

- Configuration (Phase 3a-3 preparation): a bad duration, size or file
  mode no longer stops the decode of its section, so every bad value is
  reported at once, and the problem no longer quotes the value (a secret
  shorter than four bytes was not masked). Modules can decode and locate
  nested blocks and list items with `Section.Child`, `Section.Items` and
  `Section.KeyLine`.
- Fuzz targets for the state file (`FuzzLoad`, including the refusal to
  replace a file of another schema version), control-socket responses
  (`FuzzReadResponse`) and the audit head (`FuzzOpenHead`). Removed unused
  `module.Registry.Names` and `state.Store`'s module field.
- The CA bundle of a webhook is read by the new `internal/core/tlsconfig`
  package, which HTTP checks will share (Phase 3a); behaviour unchanged.
- The unscheduled backlog moved from PLAN.md to `docs/backlog.md`, which
  also lists deferred review findings and follow-ups with a severity
  (B-001 … B-003).
- `redact`, `logging` and `cronexpr` moved under `internal/core/`; the
  prototype configuration package and its examples were removed (D-064).
- Clarified agent-only repository ownership (D-068): PLAN and Phase 5 cover
  agent delivery and the Remote contract; dashboard implementation has its
  own project plan. Product roadmap, commercial assessment and shared
  discovery moved to workspace coordination, with self-contained agent
  summaries retained locally. Documented dedicated branch/PR workflow.
- Recorded the product repositories (D-073): design, website and dashboard
  repositories, private coordination repository, and a future public
  agent-backend contract repository; project boundaries updated.
- Roadmap restructured into phases 1 to 6: repository and CI security
  baseline, core, supervisor (v1.0.0), firewall (v1.x), remote, monitor.
  New modules and capabilities ship as minor releases.
- Project renamed to **Sentinel Watchdog**; Go module path is now
  `github.com/sentinel-watchdog/sentinel-watchdog`. Binaries stay
  `sentineld` and `sentinelctl`.
- "Monitor" renamed to "supervisor" across configuration (`supervisors:`),
  types, event types (`supervisor_failed`, `supervisor_recovered`), state
  keys and docs; "monitoring" is reserved for a future host-integrity
  domain (D-062). The observe/change split is now called "observation vs
  enforcement".

### Fixed

- Design review of the whole repository (2026-10-16), findings fixed with
  regression tests:
  - an `audit_write_failed` event was missed when the intent of a SIGHUP
    reload could not be written, and published twice when a reload's
    outcome and the next socket request both found the log broken: one
    recorder now serves the socket and reloads;
  - the reload budget is measured on the daemon's clock, like the module
    calls it bounds (a clock far from wall time gave them no time at all);
  - `state.Load` with a pointer state type skipped its `Validate` method;
    JSON `null` for it is now a corrupt file, never a nil state; an error
    opening a state file names the file;
  - two declarations of one event type with different severities in one
    `Register` call were accepted;
  - the module name `core` is reserved;
  - the transport refuses a binding without a function and options without
    a peer-credentials reader at `Listen`, instead of panicking later;
    `Shutdown` reports a socket file it cannot inspect;
  - a notification route reports every unknown key and bad value, and no
    longer hides the problems of the keys after it; a YAML type error no
    longer hides other joined problems;
  - redacting a module's problems no longer rewrites the error the module
    returned.
- Unit tests failed under umask 002, the default on Ubuntu and other
  Linux desktops: `t.TempDir()` directories became group-writable and the
  configuration and state checks refused them. The packages that write
  under `t.TempDir()` now run their tests with umask 022.
- `FuzzParse` (sd_notify) failed on values that are part of the error's
  own fixed text, such as `" sock"`; it now checks that every error is
  one of the fixed texts, a stronger check (input kept as a regression).
- An unknown key in a module or central block hid the bad values next to
  it: `validate` now reports both at once. Two files of a module
  directory with `settings` are reported at the extra file and line,
  naming the first.
- The build date that `task build` links (`sentineld -version`) was the
  local time of the commit with a `Z` suffix; it is now UTC.
- Event text with a long run of stray UTF-8 continuation bytes was cut
  to nothing, valid prefix included, so an event whose `source` came from
  outside could be rejected; the cut now looks back at most three bytes
  (found by `FuzzNormalize`, backlog B-006).
- `TestRetriesWithBackoff` read the channel counters before the
  dispatcher had updated them and failed now and then under load (B-005).
- Phase 2b review (D-074): `repeat_interval` no longer stops working after
  4096 events with pending suppressed counts (the oldest expired one is
  forgotten and counted as lost); `state.Save` never replaces a state file
  with another schema version; `state.OpenDir` checks the path before it
  creates missing directories and rejects relative paths; event
  normalisation work is bounded by the event cap; Unicode format and
  separator characters are removed from event text; the smallest event
  cap holds every unshortened field (12 KiB); `Bus.Publish` returns only
  the event ID; `Dispatcher.Run` returns an error when called twice
  instead of panicking.
- Cron: a day-of-month or day-of-week field starting with `*` (such as
  `*/2`) no longer takes part in the day-matching OR rule, as in Vixie
  cron and cronie.

[Unreleased]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.5.1...HEAD
[0.5.1]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/sentinel-watchdog/sentinel-watchdog/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/sentinel-watchdog/sentinel-watchdog/releases/tag/v0.1.0
