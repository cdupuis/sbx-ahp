# Security

sbx-ahp gives remote clients control of Docker Sandboxes. This file states what
it protects, from whom, and what a reviewer checks. Report vulnerabilities
privately to the repository owner, not in a public issue.

## Assets

Control of the exposed sandboxes: their agents, files, mounted host
workspaces, credentials and network grants. The machine sbx-ahp runs on matters
more, because sbx-ahp runs as you, outside every sandbox. With `--cloud`, the
cloud personal access token controls your whole Docker Sandboxes cloud account.

## Attackers

**Anyone who can reach the listening socket.** On loopback, that is local
processes; with `--allow-remote` or a tunnel, anyone who can route to it. The
token is the only gate: 256 random bits, compared in constant time, accepted
in the `Authorization` header and, only with `--allow-query-token`, as the
`tkn` query parameter for clients such as VS Code that cannot set headers. A
token in a URL can leak through proxy logs and history; the `Origin` allowlist
still applies, so a web page cannot connect unless its origin is allowed. The realistic risk is leakage, so the token
lives in a `0600` file in a `0700` directory, is never logged, carries the
recognizable prefix `sbxahp_`, and rotation closes live connections. A
non-loopback bind takes `--allow-remote`. With `--tls-cert`, sbx-ahp serves
only TLS 1.2 or later; the key file gets the token file's owner and mode
checks, and an expired certificate is refused at startup. Every client action is validated
against server state; actions outside v1 are refused and change nothing.

**Whatever runs inside a sandbox.** A prompt-injected agent is the ordinary
case. Code in a sandbox controls the ACP messages, kit descriptors, working
directory, standard error, terminal output and exit codes sbx-ahp reads.
sbx-ahp is a new path out of the sandbox, so:

1. Everything read from a sandbox is untrusted input. It is parsed strictly
   and bounded, and never becomes a host path, a host command, a log message
   or a URL sbx-ahp fetches. A descriptor decides only what runs in its own
   sandbox.
2. sbx-ahp never acts on the host for an agent. ACP `initialize` advertises
   form elicitation and nothing else: no file system, no terminal. `fs/*` and
   `terminal/*` from an agent get `-32601`. No MCP servers are passed. No
   package outside tests imports `os/exec`; every process runs in a sandbox
   through the SDK.
3. One sandbox's agent never reaches another sandbox's sessions or terminals.
   Each ACP connection belongs to one session and routes only to that
   session's channels; a message that names another ACP session id is dropped,
   and a permission request or question with one is refused. Limits count per
   sandbox or narrower.
4. File access (`resourceList`, `resourceResolve`, `resourceRead`) is
   read-only, reaches only `file:///sandboxes/`, passes the path to a fixed
   script as an argument, keeps at most 2,000 valid entry names from at most
   1 MiB of listing output, and reads files of at most 2 MiB. Anyone with the
   token can already run a shell in the sandbox, so reading grants nothing
   new. `createResourceWatch` under `file:///sandboxes/` returns a watch
   that never reports a change (at most 64 per connection). Every other
   `resource*` method is refused.
5. Every byte from a sandbox is bounded: ACP lines (10 MiB), stored chat
   content (1 MiB per turn, 3 MiB per chat), tool results and unconfirmed tool
   input (16 KiB), pending permission requests and questions (8 per session),
   options (8 per permission request, 64 per question), questions (16 per
   request, 64 KiB encoded), titles (200 characters), discovery output
   (1 MiB), standard error kept (16 KiB), terminal content (256 KiB).

A sandbox can still fill a client's outbound queue, which closes that client's
connection until it reconnects. That costs availability, not access.

**Cloud.** The PAT file gets the same permission and ownership checks as the
token file and is read once at startup. sbx-ahp tags the processes it starts
in cloud sandboxes with an id unique to this installation, so startup cleanup
never stops another machine's gateway. Keep-alive stops after the idle limit,
so a forgotten session does not keep a cloud sandbox running indefinitely.

**Starting sandboxes.** With `--wake-local` (the default) or `--wake-cloud`,
anyone with the token can start a stopped sandbox that sbx-ahp offers, as
`sbx run` would. Only sandboxes selected by `--sandbox` whose kit names end in
`-acp` are offered, and a start is the only action taken before the sandbox
runs; its agent is then discovered like any other. To tell which local
sandboxes can keep an agent running, sbx-ahp starts the fixed command
`sh -c :` once in each running local sandbox with an agent and records only
the sandbox id and the answer, in `<config dir>/sbx-ahp/runtimes.json` (mode `0600`).

Out of scope: an attacker who already runs code on the host as you, and an
escape from a sandbox into the host, which sbx must prevent. sbx-ahp trusts
`sandboxd` and the cloud API; the SDK refuses a daemon socket that another user
serves.

## Logging

sbx-ahp never logs the token, the PAT, `Authorization` headers, query strings,
prompt text, agent output, terminal input or output, tool inputs, or the values
of a kit's ACP `env`. The ACP SDK's own records go to debug with an allowlist
of attributes, and errors are reduced to a class that carries no agent text.
At debug level only, the last 16 KiB of an agent's standard error is logged
when it exits, because a failed start is otherwise impossible to diagnose;
agents may echo prompts there.

## Reviewer checklist

1. No path accepts a connection without a valid token.
2. Token comparison is constant time, and the token never reaches logs,
   errors or AHP messages. The query token is accepted only with
   `--allow-query-token`, only as `tkn`, and query strings are never logged.
3. Token and PAT file permissions are enforced on creation and on load.
4. A non-loopback bind is impossible without `--allow-remote`, which warns
   unless TLS is on.
5. The Origin allowlist is exact and starts empty.
6. Every limit above is enforced and tested.
7. Agent standard error, terminal bytes and kit `env` values never reach logs
   above debug or any client.
8. Client actions outside v1 change no state.
9. Every process sbx-ahp starts carries its backend's tag (`sbx-ahp` locally,
   `sbx-ahp-<installation id>` in the cloud) and is stopped on shutdown and on
   the next start, only while the instance lock is held. Discovery's exec takes
   no tag and ends within its timeout.
10. `govulncheck` reports no reachable vulnerability.
11. Everything read from a sandbox is validated and bounded, and never becomes
    a host path, a host command, a log message or a fetched URL.
12. Outside tests, no package imports `os/exec`; ACP `initialize` advertises
    only form elicitation; `fs/*` and `terminal/*` get `-32601`.
13. Each session's ACP handler reaches only its own channels; a foreign ACP
    session id changes nothing.
14. Every bound that applies to sandbox data has a test.
15. Every ACP connection has its logger set before its first message, and
    sbx-ahp logs nothing through an unfiltered default logger.
16. The instance lock path depends on no flag, and a second `serve` exits 4
    before it touches any process.
17. The PAT never reaches logs, errors or AHP messages, and the installation
    tag scopes cloud cleanup to this installation.
18. Stopped sandboxes are started only for a client request on an offered
    sandbox, at most one start per sandbox at a time, and cloud sandboxes only
    with `--wake-cloud`.
