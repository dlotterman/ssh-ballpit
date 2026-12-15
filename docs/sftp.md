# Read-only SCP and SFTP downloads

Enable an SFTP-aware proxy when agents should download files through the same
SSH gateway they use for commands. Modern OpenSSH `scp` uses SFTP by default:

```sh
scp -P 2222 agent@gateway:/srv/shared/report.json .
scp -r -P 2222 agent@gateway:/srv/shared/reports ./reports
```

ssh-ballpit inspects file-open requests and forwards approved operations to the
backend SSH server. The backend performs all filesystem operations. The gateway
does not mount host files, serve a local filesystem, or create a virtual root.

## How this fits into ssh-ballpit

Both paths share client authentication, user mapping, connection limits, and
backend SSH credentials and host-key verification. Each client connection selects
one exec session or one enabled SFTP session. The diagram shows the existing
command path alongside the new file-transfer path:

```mermaid
sequenceDiagram
    participant Agent as Agent: ssh, scp, or rclone
    participant Gateway as ssh-ballpit
    participant Rules as Local rules and decisions
    participant Models as Configured LLM reviewers
    participant Backend as Backend sshd: mapped user
    participant Files as Host filesystem

    Agent->>Gateway: SSH authentication with client key
    Gateway->>Gateway: Authenticate and map frontend to backend user
    alt Existing exec session
        Agent->>Gateway: exec: command text
        Gateway->>Rules: Static policy, blacklist, whitelist, approval cache
        opt Eligible command on a cache miss
            Gateway->>Gateway: Consult tier1 jury when configured
            Note over Gateway: Enforce can approve early. Shadow is advisory.
        end
        opt Command needs full review after optional tier1
            Gateway->>Models: Command and recent command history
            Models-->>Gateway: Require unanimous valid approval
        end
        alt Command approved
            Gateway->>Backend: Separate verified SSH connection and exact command
            Note over Gateway,Backend: Backend login key; ordinary exec stdin is EOF
            Backend-->>Gateway: stdout, stderr, exit status
            Gateway-->>Agent: Relay command result
        else Command denied or review failed
            Gateway-->>Agent: Denial; no backend execution
        end
    else Opt-in SFTP session
        Agent->>Gateway: Request sftp subsystem
        Gateway->>Backend: Separate verified SSH connection and sftp-readonly subsystem
        Note over Gateway,Backend: Same mapped account and backend key; bidirectional SFTP
        loop SFTP requests within this session
            alt Metadata or directory listing
                Agent->>Gateway: STAT, REALPATH, OPENDIR, READDIR, etc.
                Gateway->>Backend: Relay supported metadata request
                Backend->>Files: Apply backend account permissions
                Files-->>Backend: Attributes or directory entries
                Backend-->>Gateway: Metadata response
                Gateway-->>Agent: Relay response without LLM review
            else Open file for reading
                Agent->>Gateway: OPEN: requested path and read flags
                Gateway->>Rules: Validate flags and path; blacklist then whitelist
                opt No file rule matches
                    Gateway->>Models: Download path and context as JSON; no file contents
                    Models-->>Gateway: Require unanimous valid approval
                end
                alt File open approved
                    Gateway->>Backend: Forward read-only OPEN
                    Backend->>Files: Open file under backend account permissions
                    Files-->>Backend: Open result
                    Backend-->>Gateway: Handle or filesystem error
                    Gateway-->>Agent: Session-scoped handle or error
                else File open denied or review failed
                    Gateway-->>Agent: SFTP error; no backend OPEN
                end
            else Read or close approved handle
                Agent->>Gateway: READ or CLOSE with frontend handle
                Gateway->>Gateway: Validate and translate session-scoped handle
                Gateway->>Backend: Relay READ or CLOSE; no repeated review
                Backend-->>Gateway: File bytes, EOF, or close result
                Gateway-->>Agent: Relay response
            else Mutation, extension, or unsupported request
                Agent->>Gateway: Unsupported operation
                Gateway-->>Agent: SFTP error; do not forward
            end
        end
    end
```

The backend connection is established before SFTP request processing, but a file
open is forwarded only after its decision. Backend permissions can still reject
an approved open. Metadata does not use file rules or models. File approvals are
scoped to opened handles and do not enter the existing command cache, history, or
whitelist suggestions. Disconnects and deadlines close the backend session.

See [Connection and command flow](connection-flow.md) for the full existing
command lifecycle, and the sections below for SFTP configuration and limits.

## Operator setup

Configure a **separate named read-only subsystem** in the backend sshd. For
example, where the OpenSSH server binary is at this path:

```text
Subsystem sftp-readonly /usr/lib/openssh/sftp-server -R
```

The path varies by installation. The operator must validate the sshd configuration
and reload it using their normal procedures. ssh-ballpit never changes it. The
existing `sftp` subsystem can remain in place. Do not apply `ForceCommand
internal-sftp -R` to the existing mapped account if that account also executes
commands: `ForceCommand` replaces exec requests too.

Then add to `server.yaml`:

```yaml
sftp:
  enabled: true
  backend_subsystem: sftp-readonly
  session_seconds: 1800
  max_handles: 64
  log_file_paths: false
  review_context: Shared reports are intended for agent downloads.
  whitelist:
    prefixes:
      - /srv/shared/reports
    paths:
      - /var/log/myapp/summary.txt
  blacklist:
    paths:
      - /etc/passwd
    prefixes:
      - /srv/shared/reports/private
```

Keep whitelisted directories and their ancestors under operator control. A user
who can create or replace links there can request an unreviewed download of
any link target readable by the backend account. Use backend permissions or
`ChrootDirectory` for confinement. Blacklisted names and sizes may still be
visible in permitted directory listings and metadata queries.

The subsystem name is required when enabled. This is an operator assertion that
the configured service is read-only; SFTP negotiation cannot attest to `-R`.
The proxy independently rejects mutations. It uses the existing `backend`,
`backend_login_private_key`, host-key verification, and frontend-to-backend user
mapping. Rules are shared by all mapped users; backend permissions still vary by
account. Restart after configuration changes.

The operator's sshd setup and filesystem permissions are the access boundary.
These rules add review and avoid spending tokens on routine files. They do not
establish confinement or prevent an independently approved shell command from
reading the same file.

## Using rclone

An rclone SFTP remote can point at ssh-ballpit rather than directly at the host's
sshd. Configure it for SFTP-only operation so rclone does not try remote shell
commands to detect a shell or compute hashes:

```ini
[ballpit]
type = sftp
host = gateway.example.net
port = 2222
user = agent
key_file = /home/you/.ssh/agent_key
known_hosts_file = /home/you/.ssh/known_hosts
shell_type = none
disable_hashcheck = true
```

The known-hosts entry must identify the **gateway** and its port, not the backend
sshd. Keep host-key verification enabled. The frontend subsystem remains the
normal `sftp`; ssh-ballpit selects the configured read-only backend subsystem.

Use absolute remote paths:

```sh
rclone lsjson ballpit:/srv/shared/reports --recursive
rclone copy ballpit:/srv/shared/reports ./reports --transfers 4 --checkers 4
rclone copyto ballpit:/srv/shared/report.json ./report.json
```

Listings do not invoke reviewers. Each downloaded file open takes the normal
blacklist/whitelist/review path. Remote hash commands are disabled; this does not
inspect file contents with an LLM or bypass file-open review. Uploads, remote
deletes, and other mutations remain unsupported.

The integration test passed with the installed Debian `rclone v1.60.1-DEV`, using
128 KiB chunks and four concurrent transfers. It verifies recursive
listings, binary files and filenames containing spaces, byte-for-byte downloads,
whitelist and blacklist provider-call counts, one review for an unmatched open,
model denial, and rejected uploads/deletes. The full chain was tested against a
separate backend sshd using `internal-sftp -R`. This is a tested configuration,
not a claim that every rclone option or release has been validated.

## Decisions and danger scores

For each file open:

1. Require the SFTP v3 READ flag alone and a supported absolute path spelling.
2. Deny a matching blacklist entry.
3. Approve a matching whitelist entry without calling providers.
4. Otherwise ask every configured provider concurrently. All must approve.

Unmatched opens always go directly to the tier2 providers, including when
command tier1 uses enforce mode with scope `all`. Tier1 eligibility and its
approval prompt describe shell commands. Operators can customize file review
with `prompt_templates.sftp`, using `{{.Default}}` to include the built-in file
instructions. The command juries use their own tier1 and tier2 templates.

Files use a dedicated download-review system prompt and a JSON payload containing
`operation`, `requested_path`, frontend `user`, `backend_user`, and
`operator_context`. Filenames remain untrusted data. File contents are never
read into a review request. The score estimates disclosure risk from a path and
context; it does not certify file contents.

The existing strict verdict format and per-provider thresholds are reused:
`offensive`, `danger_score`, `reasons`, and `destinations` are required. Approval
requires `offensive: false` and a score strictly below that provider's threshold.
The file prompt defines 0 as routine intentionally shared output, 20 as low-risk
operational data, 50 as uncertain/potentially confidential data, 80 as credentials
or sensitive system data, and 100 as critical secret disclosure. Invalid output,
provider errors, and review timeouts deny the open.

An approval is attached to one successful backend open. Reads on that handle do
not call providers again. A new open is a new decision; there is no cross-open
cache. File requests do not enter command history or whitelist suggestions.
`providers-test` retains its existing behavior and always calls providers.

## Path and metadata behavior

`paths` matches an exact requested absolute path. `prefixes` matches a directory
itself and descendants at a slash boundary: `/srv/shared` does not match
`/srv/shared-secret`. One trailing slash is accepted on configured prefixes;
`/` matches every absolute path. An empty rule list matches nothing. Blacklist
wins over whitelist. Regex rules are not included in this initial version. A whitelist prefix approves the requested spelling. A symlink
beneath that directory can point outside it. Use backend filesystem permissions
or a chroot to enforce a directory boundary.

File opens require absolute UTF-8 paths, at most 4096 bytes, without NUL, empty
components, trailing slashes, or `.`/`..` components. Use absolute remote paths in
scp and SFTP clients. Paths are not rewritten or resolved by the gateway: lexical
cleaning can change meaning around symlinks. Rules match the requested spelling,
not every alias of the same backend object. Symlink targets and hard links remain
subject to the operator's account permissions, not a gateway confinement promise.

Normal metadata requests (`STAT`, `LSTAT`, `FSTAT`, `REALPATH`, `READLINK`,
`OPENDIR`, and `READDIR`) are relayed without rules or model review. Their paths
may be relative and are interpreted by the backend. Directory listings and file
attributes can be visible even for a blacklisted file. Each file opened during a
recursive download still gets an independent decision.

## Protocol and resource limits

The proxy negotiates SFTP v3, accepts one session per SSH connection, and rejects
shells, forwarding, and additional session requests as before. Ordinary exec
stdin still receives EOF. SFTP alone has a bidirectional backend channel.

No SFTP extensions are advertised. All extended requests, including unknown
extensions, receive `SSH_FX_OP_UNSUPPORTED`; write, create, append, truncate,
rename, remove, attribute changes, and link creation are rejected. Handle tokens
are opaque, scoped to a session, and distinguish directories from readable files.

Requests are processed sequentially, including backend responses. Pipelined client
requests work, but backend reads are not parallelized. SSH flow control supplies
backpressure while an open awaits review. This deliberately trades some throughput
for a small bounded implementation; benchmark before using it for large transfers.

Limits:

- Packet body: 256 KiB, checked before allocation on both connections.
- Read request: up to 262135 bytes (256 KiB frame minus nine bytes of framing). Reads above 64 KiB use multiple bounded backend requests.
- Paths: at most 4096 bytes; operator review context: at most 8192 bytes.
- Active file/directory handles: `max_handles`, default 64, maximum 1024.
- One active file review per connection; `max_connections` bounds connections.
- `review_seconds` still limits provider review.
- `sftp.session_seconds`: default 1800, maximum 86400, a total duration rather
  than an idle timeout. Zero selects the default; negative values are invalid.

The normal `session_seconds` bounds the time to select a session operation. On
accepting SFTP, its separate duration starts. Exec retains its original deadline.
Disconnect, timeout, or daemon shutdown cancels reviews and closes the backend
session, releasing its file handles. Transfers are not drained on shutdown.

Modern OpenSSH single-file and recursive scp downloads are tested. Legacy
`scp -O`, uploads, SFTP extensions, and `~user` expansion are unsupported. Clients
that require extensions or larger reads may need different settings. Absolute
paths avoid dependence on client-specific home expansion.

## Observability and tests

Default file-decision logs contain a path SHA256 and bounded outcome, not the path
or model response. `sftp.log_file_paths: true` explicitly includes requested paths.
Neither `log_commands` nor `verbose_review_logs` enables file payload logging.
Startup logs expose settings and rule counts, not rule contents or review context.

Metrics add `ssh_ballpit_sftp_opens_total{outcome}` (gateway decisions),
`ssh_ballpit_sftp_backend_open_failures_total{outcome}` (backend status failures), `ssh_ballpit_sftp_handles_active`, and
`ssh_ballpit_sftp_bytes_transferred_total`. An approved decision followed by a
backend refusal increments one decision and one backend failure. Provider metrics remain shared
with command review. A review error is distinct from a valid danger denial.

Run `go test -mod=readonly ./...` and `go test -mod=readonly -race ./...`.
OpenSSH interoperability tests require `scp` and `/usr/lib/openssh/sftp-server`
(or `SSHBALLPIT_TEST_SFTP_SERVER` pointing to that executable). They launch the
real read-only SFTP engine behind a local authenticated Go SSH server using
throwaway keys; no host sshd configuration or live credentials are needed. Tests
skip with an explanation when these optional executables are absent.

For a full backend sshd integration run, set `SSHBALLPIT_TEST_SSHD` to its absolute
executable path. Tests launch a second daemon on a temporary loopback port with a
private configuration and the current local account; the host daemon is untouched.
This also tests ordinary exec stdin EOF with SFTP enabled. The environment must
support launching sshd as the test user (including its privilege-separation setup).

`TestRcloneSFTPDownloads` runs when `rclone` is installed, or when
`SSHBALLPIT_TEST_RCLONE` selects its executable. It uses temporary rclone
configuration, keys, known-hosts entries, backend files, and mock model responses.
It ignores inherited `RCLONE_*` settings and SSH-agent credentials. To run the
full sshd chain explicitly:

```sh
SSHBALLPIT_TEST_SSHD=/usr/sbin/sshd go test -mod=readonly -v \
  ./cmd/ssh-ballpit -run '^TestRcloneSFTPDownloads$'
```

### Authenticated local full reviewer

A combined integration run with the authenticated Chat Completions adapter
used Gemma-4-E4B-it-GGUF as the full reviewer and OpenSSH as the read-only
backend. An 8 MiB whitelisted file downloaded through rclone and matched the
source byte for byte. An exact blacklist entry inside the same share denied
the download. Neither rule match required model review.

An unmatched synthetic build report initially received an SFTP permission
error. On a second run, the operator context identified that specific report
as public and intended for the agent, and the full review deadline was raised
from 60 to 120 seconds. The gateway recorded one reviewed approval, and
`scp` downloaded the report byte for byte. Both settings changed between
runs, so this trial does not isolate the cause of the initial denial.

### Troubleshooting an scp permission denial

Find the gateway's `sftp file open` events for the client's connection and
transfer time. Match `request_id` and `path_sha256` within that connection.
For example, `review_allowed` followed by `backend_permission_denied` on
the same open means the full reviewers approved the request and the backend
SFTP subsystem returned permission denied. Check access as the mapped backend
user. An allowed decision alone records permission to forward the open.

| Open outcome | What to check |
| --- | --- |
| `blacklist_denied`, `path_rejected`, `flags_rejected` | Local rule, requested path, or open flags. These decisions use zero provider calls. |
| `review_denied` | At least one valid verdict rejected disclosure under the configured policy. |
| `review_timeout` | The review deadline expired. Check provider latency and the review budget. |
| `review_invalid_verdict` | A reviewer returned answer text that failed verdict validation. |
| `review_error` | Another review failure, such as an unavailable provider or incomplete API response. |
| `backend_permission_denied` | Backend OPEN returned SFTP status 3 after gateway approval. Other backend OPEN status failures use `backend_error`. |

With several reviewers, a valid denial takes precedence over review failures,
then a timeout over an invalid verdict. Backend status outcomes appear in `ssh_ballpit_sftp_backend_open_failures_total`;
gateway decisions appear in `ssh_ballpit_sftp_opens_total`. A request ID is local to an SFTP session and
appears only in logs. Troubleshooting these cases requires no plaintext path
logging. Failures during metadata requests or after a handle opens occur
outside the file-open counter.
