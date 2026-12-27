# Configuration reference

Sentinel is configured in YAML only. This page documents schema
`version: 1`: the central file and the rules every module directory
follows. The supervisor documents its own keys in
[supervisor.md](supervisor.md). Design:
[ADR-0015](adr/0015-modules-and-configuration-layout.md).

`sentineld` loads and applies this configuration, `sentinelctl validate`
checks it, and `sentinelctl reload` or SIGHUP applies a change without a
restart ([Reload](#reload)). The supervisor is the one module implemented;
`firewall` and `remote` are planned and refused when enabled.

- [Files and load order](#files-and-load-order)
- [File ownership and modes](#file-ownership-and-modes)
- [Strictness](#strictness)
- [Environment variables and secrets](#environment-variables-and-secrets)
- [Value formats](#value-formats)
- [daemon](#daemon)
- [notifications](#notifications)
- [modules](#modules)
- [Reload](#reload)
- [Module directories](#module-directories)
- [Supervisor](#supervisor)
- [For module authors](#for-module-authors)

## Files and load order

```
/etc/sentinel/
├── sentinel.yaml      central file: daemon, notifications, module switches and safety gates
├── supervisor/        read only when modules.supervisor.enabled is true
│   ├── 10-nginx.yaml
│   └── 20-backup.yaml
└── firewall/          read only when modules.firewall.enabled is true
    └── policies.yaml
```

1. The central file is read first (default `/etc/sentinel/sentinel.yaml`).
   Its top-level keys are `version`, `daemon`, `notifications` and
   `modules`.
2. For every **enabled** module, the directory `<dir of the central
   file>/<module name>/` is read: regular `*.yaml` and `*.yml` files in
   lexical byte order. Hidden files and other extensions are ignored;
   subdirectories are ignored with a warning. There is no per-module path
   override.
3. The directory of a **disabled** module, or of a module not named
   under `modules`, is not read at all, so its files may reference
   environment variables that are not defined yet. `sentinelctl validate
   -all` reads the directories of every available module
   anyway; the daemon reports unread directories as ignored.
4. Every file, central or module, holds exactly one YAML document whose
   top level is a mapping, declares `version: 1`, and is at most 4 MiB.

Only the central file configures the core and arms modules. A file in a
module directory describes *what* the module does and can never enable a
module, change the socket or the notification channels, or relax a
safety gate (ADR-0015 rule 1).

## File ownership and modes

Before reading anything, the loader checks:

- every directory looked into while the path of the configuration
  directory is resolved: its parents up to `/`, every directory a
  symbolic link on the way leads through, and every directory a `..`
  leaves (whoever can write one of them can replace a link or a directory
  in it); each component must be a directory or a link;
- the configuration directory itself, the central file, each module
  directory that is read, and each file in it.

Each must be owned by **root or by the user running `sentineld`**, and must
not be writable by group or others. A parent directory writable by others
is accepted only with the sticky bit (as `/tmp`), where other users cannot
rename entries they do not own. Otherwise another local user could change
what a root daemon executes, for example by creating a module directory
for an enabled module that has none (D-070).

```
/etc/sentinel/sentinel.yaml: is writable by group or others (mode 0664); remove the write bits with chmod go-w
```

The configuration directory is opened once and every later file is
resolved relative to that open directory (Go's `os.Root`), and each file is
checked after it has been opened: the file that is checked is the file
that is read. Consequences:

- **a symbolic link may only name an entry of its own directory**: the
  central file may link to another file of the configuration directory,
  a module directory to a sibling directory, a module file to another
  file of the same module directory (`alpha.yaml -> alpha-v2.yaml`). A
  link to a path in any other directory, even a subdirectory, is an
  error, because that directory would not be checked;
- named pipes, sockets and devices in a module directory are ignored with
  a warning, and opening a file never blocks.

## Strictness

A file valid for 1.0 stays valid in every 1.x; a key added later is
refused by older releases ([compatibility](compatibility.md)).

The loader rejects, with file and line number:

- unknown keys at any level (with the list of valid keys);
- duplicate keys in any mapping (such as `enabled: true` followed by
  `enabled: false`, or a module listed twice), and YAML merge keys
  (`<<:`), which add keys that are not written in the file (D-071).
  Anchors are allowed, and aliases as values, never as keys (`? *name`);
- wrong value types (`shutdown_timeout: 30`, `enabled: "yes"`: a quoted
  value is a string, never a boolean);
- unknown module names, and enabling a module that is planned but not
  implemented in this release or not built into this binary;
- unknown or not-yet-implemented notification types and unknown enum
  values;
- more than one YAML document per file, and excessive YAML alias
  expansion.

Size limits: 4 MiB per file, 1000 entries of any kind per module
directory, at most 16 MiB read in total (each read is limited by what remains, and
bytes read by a failed read count too; a read takes one extra byte to
tell a file at the limit from a larger one), and
environment variables may add at most 4 MiB to a file.

All problems are collected and reported together:

```
invalid configuration (2 problem(s)):
  - /etc/sentinel/sentinel.yaml: line 7: unknown field "sockets" (valid fields: access, log, shutdown_timeout, socket, socket_group, socket_mode, state_dir, timezone)
  - /etc/sentinel/sentinel.yaml: notifications.channels[ops].url: line 12: scheme must be http or https
```

Every problem about a value names its line, after the dotted path. A key
left out of the file takes its default and has no line of its own: a
problem with it names the line of the block that should hold it.

Legal but risky settings produce **warnings**: a plain-HTTP webhook,
`insecure_skip_verify: true`, an `admin_group`, ignored subdirectories. A
non-empty value shorter than 4 bytes also warns, because it is too short
to be masked in logs: a `${NAME}` value, or a value under a
secret-looking key in a notification header or a supervisor
`environment`.

## Environment variables and secrets

Scalar **values** may reference environment variables as `${NAME}`:

```yaml
url: ${SENTINEL_WEBHOOK_URL}
headers:
  Authorization: Bearer ${SENTINEL_WEBHOOK_TOKEN}
```

Rules (D-006):

- `NAME` must match `[A-Za-z_][A-Za-z0-9_]*`.
- An undefined variable is an error (an empty but defined variable is
  allowed). There is no `${NAME:-default}` syntax.
- `$${` produces a literal `${`. A `$` not followed by `{` is kept as-is.
- Keys are never expanded. Expansion happens after YAML parsing, so a
  variable value can never change the document structure.
- Expansion is not recursive.
- An unquoted value is re-typed after expansion (`attempts: ${N}`
  becomes an integer). Quote it to force a string: `"${N}"`.
- Inside a flow list (`[...]`) or flow mapping (`{...}`), quote values
  that start with `${`: an unquoted `{` would open a mapping.

**Secrets** belong in the environment, never in YAML. Under systemd, use a
root-only environment file referenced by a drop-in:

```ini
# /etc/systemd/system/sentineld.service.d/secrets.conf
[Service]
EnvironmentFile=/etc/sentinel/secrets.env   # mode 0600, owner root
```

`sentinelctl config show` prints a redacted view: webhook URLs
are reduced to scheme and host and header values are masked except for
well-known safe headers (`Content-Type`, `Accept`, `User-Agent`, …).
An environment value that appears in the host or in a safe header is
masked there too. Modules redact their own sections. Do not put a secret in
a host name, a unit name, a path or a schedule: those are shown in status,
events and the audit log.

Configuration problems never quote a value that came from an environment
variable: it appears as `[REDACTED]` (values shorter than 4 bytes are
too short to mask safely). YAML type errors do not quote the offending
value at all; the line number locates it.

Names are not secrets: the name of a service, job or channel appears in the
log, events, the audit log and, for a job waited for at a shutdown, in
`systemctl status`, which every local user can read. Do not build one from
a secret variable.

## Value formats

| Kind | Format | Examples |
|---|---|---|
| Duration | Go duration string. Integers are rejected. | `500ms`, `15s`, `10m`, `2h`, `1h30m` |
| Size | Integer bytes or number + unit. `KB/MB/GB/TB` = powers of 1000, `KiB/MiB/GiB/TiB` = powers of 1024. | `1073741824`, `512MiB`, `1GB` |
| File mode | **Quoted** octal string. | `"0660"`, `"0640"` |
| Name | `^[a-z0-9][a-z0-9._-]{0,62}$` | `ops`, `api-health` |
| Module name | `^[a-z][a-z0-9_]{0,31}$` | `supervisor`, `firewall` |
| Path | Absolute and clean (no `..`, `.`, `//`, trailing `/`). | `/var/lib/sentinel` |
| Group | Account name or numeric id. | `sentinel`, `1001` |

An omitted field, or one set to its zero value, takes its default.
Explicit invalid values are rejected.

## daemon

```yaml
daemon:
  socket: /run/sentinel/sentinel.sock
  socket_mode: "0660"
  socket_group: sentinel
  state_dir: /var/lib/sentinel
  timezone: Local
  shutdown_timeout: 30s
  log:
    level: info
    format: auto
  access:
    operator_group: sentinel-operators
    admin_group: ""
```

| Key | Default | Validation / notes |
|---|---|---|
| `socket` | `/run/sentinel/sentinel.sock` | absolute, clean, not `/`, ≤ 107 bytes; its lock `<socket>.lock` must give group and others no permission (sentineld refuses to start otherwise: `chmod 600` it) |
| `socket_mode` | `"0660"` (when absent or null) | owner must have read/write, so `"0000"` is rejected; world-writable rejected |
| `socket_group` | (none) | group allowed to connect: grants the `read` tier (ADR-0012); without it the socket has sentineld's own group, root in the packages |
| `state_dir` | `/var/lib/sentinel` | absolute, clean, not `/`; core and module state files, the audit log (`audit.jsonl`, `audit_head.json`, D-077) and the lock `sentineld.lock` (one daemon per state directory, D-092) live below it |
| `timezone` | `Local` | IANA name; the time zone database is embedded. Cron jobs that set no `timezone` schedule in it |
| `shutdown_timeout` | `30s` | 1s to 10m |
| `log.level` | `info` | `debug`, `info`, `warn` (or `warning`), `error`; case-insensitive |
| `log.format` | `auto` | `auto` (journal under systemd, text otherwise), `text`, `json`, `journal` |
| `access.operator_group` | (none: root only) | may restart services (`operate` tier) |
| `access.admin_group` | (none: root only) | may change the firewall (`admin` tier): root-equivalent, warns |

The socket's directory is created (0755) if missing and checked like the
configuration directory: owned by root or the daemon user and not writable
by group or others, on the whole path. `socket_group` and the `access`
groups are resolved when sentineld starts; a group that does not exist
stops it. A group is a name or a numeric id (`1001`), never a name made of
digits; an id is used as is, without a lookup. An id is at most
4294967294, and `socket_group` at most 2147483647 (the socket's `chown`).
Static builds read `/etc/group` only, so give a group defined only in LDAP
or SSSD by its id. A user's operator or admin rights come from
the groups the kernel reports for the connecting process (`SO_PEERGROUPS`,
Linux 4.13 or later), not from the user database; a user added to a group
gets the rights from their next login (D-076).

## notifications

Channels shared by every module, and the route of the core's own events.
Only `type: webhook` exists; `slack` and `teams` are reserved and rejected
as "planned but not implemented". What is sent, when and how:
[notifications.md](notifications.md).

```yaml
notifications:
  core: [ops]                 # route of the core's own events
  channels:
    - name: ops
      type: webhook
      url: ${SENTINEL_WEBHOOK_URL}
      method: POST
      timeout: 10s
      headers:
        Authorization: Bearer ${SENTINEL_WEBHOOK_TOKEN}
      retry: {attempts: 3, delay: 5s, backoff: exponential, max_delay: 1m}
      success_status_codes: [200, 202, 204]
      repeat_interval: 30m
      tls: {ca_file: /etc/pki/internal-ca.pem}
```

`core` and the `notifications` of module items are **routes**: a list of
channel names, or `{channels: [...], events: [...]}` to filter event types
(D-004). Without a route an event is only logged. `core` may name only
configured channels and the core's
[event types](notifications.md#event-types).

| Key | Default | Validation / notes |
|---|---|---|
| `name` | required | name format, unique |
| `type` | required | `webhook` |
| `enabled` | `true` | |
| `url` | required | `http` or `https` with host; a port, if given, 1 to 65535; `http` warns |
| `method` | `POST` | `POST`, `PUT` |
| `timeout` | `10s` | 100ms to 5m, per attempt |
| `headers` | `Content-Type: application/json` added if absent | valid header names, unique ignoring case (`X-A` and `x-a` are one header); values without control characters except TAB |
| `retry.attempts` | `3` | 1 to 10, including the first attempt |
| `retry.delay` | `5s` | 0 to 24h |
| `retry.backoff` | `exponential` | `fixed`, `exponential` |
| `retry.max_delay` | `1m` | 0 to 24h, ≥ `delay` |
| `success_status_codes` | any 2xx | 200 to 599, not 3xx (redirects are never followed) |
| `repeat_interval` | `0s` (every event) | 0 to 24h; the same event (module, source, source type, event type) at most once per interval; at most 4096 events tracked per channel |
| `tls.ca_file` | system roots | absolute path to a PEM bundle, not `/`; `validate` reads it for every enabled channel; a regular file owned by root or the daemon user, not group/other-writable; a link only to another file of the same directory; new content under the same path needs a restart (see [notifications](notifications.md)) |
| `tls.server_name` | from the URL | |
| `tls.insecure_skip_verify` | `false` | warns |

## modules

One entry per module. `enabled` is the module switch (default `false`);
the other keys of the block are the module's **safety gates and
switches**, documented by each module (for example the supervisor's
`processes` and `systemd_restart`, and the firewall's `mode` and
`dry_run`, ADR-0003).

```yaml
modules:
  supervisor:
    enabled: true
    processes: false   # true lets it run process services and cron jobs (D-084 (1))
    systemd_restart: false  # true lets it restart systemd services with recovery (D-095)
  firewall:
    enabled: false
    mode: read_only
    dry_run: true
```

- A name that this binary does not know is an error, even when disabled
  (typos are caught).
- Enabling a module that is **planned** (not implemented in this release)
  or **not built** into this binary (excluded with a build tag) is an
  error. Listing it disabled is allowed.
- An empty block (`supervisor:`) means "disabled".

Known modules: `supervisor` (implemented), `firewall` (planned, Phase 4)
and `remote` (planned, Phase 5). Any other name, such as `monitor`, is
an unknown module; another module is added only once it is decided
(D-117).

## Reload

`sentinelctl reload` (tier `operate`) and SIGHUP read every file again
(D-075, D-078, D-088):

- **All or nothing.** The new configuration is validated as a whole; on
  any problem nothing changes, `sentinelctl reload` prints every problem
  (one per line) and exits 1, and `config_reload_failed` is published.
- **Only what changed restarts.** A module whose configuration changed
  (switch, central block, files, channels) is stopped and started again;
  the others keep running. Comments, key order and layout do not count;
  a changed `${VARIABLE}` value does. A change of `daemon.timezone`
  restarts every module. A module whose old instance did not stop (its
  `Stop` failed or did not return in time) is never started beside it, by
  this reload or a later one, and every reload reports it as failed until
  you restart sentineld.
- **What is down is tried again.** An enabled module that is not running,
  because its start failed or an earlier reload had no time left for it, is
  started by the next reload, even with unchanged files (D-116).
- **In place where a module can.** The supervisor takes a changed
  configuration in place (`reconfigured`): only the services whose
  definition changed are stopped and started again
  ([supervisor reload](supervisor.md#reload)); a change of
  `daemon.timezone` restarts none of them and moves only the jobs that
  inherit it. When it applies a change only
  in part, the reload is `partial` and the next reload tries again, even
  with unchanged files.
- **Applied at once:** `shutdown_timeout`, `timezone`, `log.level`,
  `access.*` (from the next request), `notifications.core` and the module
  routes. A change of `notifications.channels` replaces the dispatcher:
  deliveries still queued for the old channels are abandoned and counted
  in `sentinelctl status`, so nothing is sent to an endpoint just removed
  or rotated. New content in a `tls.ca_file` whose path did not change is
  not a change of the channel: it needs a restart.
- **Restart required:** `socket`, `socket_mode`, `socket_group`,
  `state_dir` and `log.format` are bound at start-up. A reload keeps their
  running value and returns a warning.
- **Bounded and serialised.** One reload at a time, within twice
  `shutdown_timeout`; each module's `Stop` or `Start` gets
  `shutdown_timeout` or what is left of that budget, whichever is
  shorter, and past it the modules not started yet are reported as
  failed. Reading the files and resolving groups are bounded too: a
  reload stuck there (a stalled file system or NSS lookup) answers
  `unavailable`, and the next reloads are refused until it returns. A
  SIGHUP received during start-up reloads once the start is over; a
  reload is refused while sentineld stops, also while it waits for jobs
  (`on_shutdown: wait`), and while the audit chain is broken.
- **Audited.** Every reload is recorded as `core.config_reload` with the
  digest of the old and the new configuration, before anything changes.
  `sentinelctl status` shows the running digest (`sha256:…`, over the
  files as read, before `${VARIABLE}` expansion) and the last reload.

## Module directories

For an enabled module, `<dir of sentinel.yaml>/<module>/` holds its
content. Common rules (ADR-0015 rule 6):

- every file declares `version: 1`;
- files are read in lexical byte order (use prefixes such as `10-`, `20-`);
- lists in different files are merged by the module; names must be unique
  within the module;
- a `settings` block may appear in **at most one** file of the directory;
- whether the directory is required is the module's decision: the
  supervisor starts empty with a warning, the firewall refuses to start.

## Supervisor

The supervisor's directory (`<dir>/supervisor/`) holds `settings` (in at
most one file), `services` (http, process and systemd services) and
`jobs` (cron jobs). Its central block takes two switches, both `false` by
default: `processes`, without which process services and jobs are
validated but never started, and `systemd_restart`, without which systemd
services are observed but never restarted. Its keys, states, events and
commands are in [supervisor.md](supervisor.md).

## For module authors

`config.Load` never imports a module. The daemon passes the names it knows
(`LoadOptions.Modules`, from `module.Registry.Availability`), and each
module receives a `config.ModuleConfig`:

| Field | Content |
|---|---|
| `Name`, `Enabled`, `Availability` | the module switch and what this binary can do |
| `Central` | the module's block in the central file, without `enabled` |
| `Dir`, `DirExists` | the module directory and whether it exists |
| `Files` | one `config.Section` per file, in order, without `version` |
| `Channels` | the names of the configured notification channels, to validate the module's routes |
| `Timezone` | `daemon.timezone`, validated and defaulted (an IANA name or `Local`) |

Decode a section with `Section.Decode(&v)`: unknown keys and type
mismatches become a `*config.ValidationError` whose problems carry the
file and line; a bad value does not stop the decode, so every bad value
is reported, and none is quoted (it may be a secret). To decode and
locate nested parts one at a time, `Child(key)` returns a block as a
`Section`, `Items(key)` returns each item of a list as a `Section`, and
`KeyLine(key)` gives the line of a key, for the problems a module finds
itself. Return problems from `Configure` the same way, so that
`sentinelctl validate` reports everything at once.
