# sbx-ahp

`sbx-ahp` serves the [Agent Host Protocol](https://github.com/microsoft/agent-host-protocol)
(AHP) for the ACP agents in your [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/),
local and, optionally, cloud. A remote AHP client can list the sandboxes, chat
with each one's agent, answer its permission prompts and questions, cancel a
turn, and open a shell in the sandbox.

It runs on your machine, speaks AHP over WebSocket to clients, and speaks ACP
to each sandbox's agent through the [Docker Sandboxes Go SDK](https://github.com/docker/sandbox-sdk).
It never runs `sbx` and starts no process on your machine: every agent and
shell runs inside its sandbox.

> [!WARNING]
> Whoever holds the token can drive every exposed agent and open a shell in
> every exposed sandbox. Through either, they can read and write every file the
> sandbox can reach, including the workspace it mounts from your machine, and
> use the sandbox's credentials and network access. Treat the token like an SSH
> key to those sandboxes. See [SECURITY.md](SECURITY.md).

## Install

```sh
GOPRIVATE=github.com/cdupuis go install github.com/cdupuis/sbx-ahp/cmd/sbx-ahp@latest
```

Building from a clone works too: `go build ./cmd/sbx-ahp`. sbx-ahp needs Go
1.27 and runs on macOS and Linux.

## Requirements

- `sbx` signed in (`sbx login`).
- The daemon's public API. sbx 0.56.0 serves it only after these settings:

  ```sh
  sbx settings set platform.allowExperimentalFeatures true
  sbx settings set feature.public-api true
  sbx daemon restart
  ```

  `sbx-ahp list` exits with status 3 and prints these commands when the API is off.
- A sandbox whose kits declare one ACP agent with
  `com.docker.sandbox/acp@1`, for example Claude with the `claude-acp` mixin.

## Use

```sh
sbx-ahp list          # which sandboxes sbx-ahp would expose, and why not
sbx-ahp serve         # serve on ws://127.0.0.1:8765/ahp
sbx-ahp token         # print the token, in another terminal
```

Connect an AHP client to `ws://127.0.0.1:8765/ahp` with the header
`Authorization: Bearer <token>`. Clients that cannot set headers, such as VS
Code, send the token as `?tkn=<token>`, which sbx-ahp accepts only with
`--allow-query-token`. Clients that send an `Origin` header, such as VS Code and
AgentHostClient on iOS, need it allowed with `--allow-origin`.

A session's working directory names a sandbox path. sbx-ahp lists folders
and reads files (read-only, up to 2 MiB) under `file:///sandboxes/`, its
`defaultDirectory`, so clients such as VS Code can pick a workspace inside a
sandbox and open its files. A client that sends a folder
on its own machine instead gets the sandbox's default directory.

Each exposed sandbox is one AHP agent. Its provider id is the backend and the
sandbox id with only lowercase letters and digits kept, such as
`locald4d1c0386bcf…`, because clients such as VS Code build URI schemes from
it. Name a sandbox in a working directory or terminal `cwd` as
`file:///sandboxes/<sandbox>/<path>`, where `<sandbox>` is a unique sandbox
name or its backend-qualified id, such as `local:<id>`.

Local sandboxes created on sbx's Docker Next runtime cannot keep an agent
running. The API does not report a sandbox's runtime, so sbx-ahp starts
`sh -c :` once in each running local sandbox with an agent: if the daemon
refuses, sbx-ahp never exposes the sandbox, and `sbx-ahp list` shows it only
with `--all`. The answers are kept in `<config dir>/sbx-ahp/runtimes.json`.

A stopped sandbox whose kits include one named like `claude-acp` is offered
as an agent marked "(stopped)"; a local one only after sbx-ahp has seen it
run on a runtime that keeps agents running. The first session, terminal or
file request for it starts the sandbox, which can take a minute, and then
reads its agent as usual. A session created this way works in the sandbox
root unless the client names a folder. `--wake-local=false` and
`--wake-cloud` turn this off for local sandboxes and on for cloud ones;
starting a cloud sandbox uses your cloud account.

`sbx-ahp token --rotate` replaces the token. The running gateway notices within
two seconds and closes every connection.

`sbx-ahp serve` with no subcommand runs `serve`. `sbx-ahp version` prints the
version and the SDK and protocol versions it was built with.

### Settings

Every `serve` flag has an environment variable; the flag wins.

| Flag | Variable | Default |
|---|---|---|
| `--listen HOST:PORT` | `SBX_AHP_LISTEN` | `127.0.0.1:8765` |
| `--allow-remote` | `SBX_AHP_ALLOW_REMOTE` | off |
| `--allow-query-token` | `SBX_AHP_ALLOW_QUERY_TOKEN` | off |
| `--sandbox NAME_OR_ID` (repeatable) | `SBX_AHP_SANDBOXES` | all sandboxes |
| `--allow-origin ORIGIN` (repeatable) | `SBX_AHP_ALLOW_ORIGINS` | none |
| `--token-file PATH` | `SBX_AHP_TOKEN_FILE` | `<config dir>/sbx-ahp/token` |
| `--socket PATH` | `SBX_AHP_SOCKET` | the SDK default |
| `--poll-interval DURATION` | `SBX_AHP_POLL_INTERVAL` | `2s` |
| `--max-clients N` | `SBX_AHP_MAX_CLIENTS` | `8` |
| `--max-sessions-per-sandbox N` | `SBX_AHP_MAX_SESSIONS_PER_SANDBOX` | `8` |
| `--max-terminals-per-sandbox N` | `SBX_AHP_MAX_TERMINALS_PER_SANDBOX` | `4` |
| `--log-level LEVEL` | `SBX_AHP_LOG_LEVEL` | `info` |
| `--log-format FORMAT` | `SBX_AHP_LOG_FORMAT` | `text` |
| `--local` | `SBX_AHP_LOCAL` | on |
| `--cloud` | `SBX_AHP_CLOUD` | off |
| `--cloud-username USERNAME` | `SBX_AHP_CLOUD_USERNAME` | |
| `--cloud-pat-file PATH` | `SBX_AHP_CLOUD_PAT_FILE` | |
| `--cloud-poll-interval DURATION` | `SBX_AHP_CLOUD_POLL_INTERVAL` | `10s` |
| `--cloud-keepalive DURATION` | `SBX_AHP_CLOUD_KEEPALIVE` | `30m` |
| `--cloud-idle-limit DURATION` | `SBX_AHP_CLOUD_IDLE_LIMIT` | `2h` |
| `--tls-cert PATH` | `SBX_AHP_TLS_CERT` | none: serve `ws://` |
| `--tls-key PATH` | `SBX_AHP_TLS_KEY` | |
| `--wake-local` | `SBX_AHP_WAKE_LOCAL` | on |
| `--wake-cloud` | `SBX_AHP_WAKE_CLOUD` | off |
| `--running-only` | `SBX_AHP_RUNNING_ONLY` | off |

`<config dir>` is `~/Library/Application Support` on macOS and
`$XDG_CONFIG_HOME` or `~/.config` on Linux. One `serve` runs per user: a second
one exits with status 4.

Use `--running-only` with a local daemon that serves the running-only process
API. Discovery and chat refuse stopped sandboxes, including when a sandbox
stops between discovery and the request. The gateway exits if the daemon
lacks this API. In this mode, provider IDs carry the `runningonly` prefix so
clients can require the running-only policy when selecting a provider.

Exit statuses: 0 success, 1 internal error, 2 bad flags or an unsafe token
file, 3 the daemon or cloud API is unreachable, unauthenticated or lacks a
feature, 4 another `serve` is running, 5 the address cannot be bound.

`--log-level debug` logs the last 16 KiB of an agent's standard error when it
exits. Agents may echo prompts there, so debug logs can contain prompt text.

## VS Code

VS Code's agent UI (VS Code Insiders 1.141 or later) connects as a remote agent
host. Start sbx-ahp with query tokens and VS Code's origin allowed, and print
the token:

```sh
sbx-ahp serve --allow-query-token --allow-origin vscode-file://vscode-app
sbx-ahp token
```

Add the host to your user `settings.json`:

```json
"chat.remoteAgentHosts": [
  { "name": "sbx", "address": "127.0.0.1:8765/ahp", "connectionToken": "<token>" }
]
```

Open the Agents window (`code-insiders --agents`, or **Chat: Open Agents
Window**), select **New**, choose the `sbx` host, pick a sandbox's agent in the
agent picker, and use **Choose Workspace** to pick a folder in that sandbox. Editor windows read `chat.workspaceRemoteAgentHosts` instead
(Insiders 1.145 or later); add the same entry there to use sbx-ahp from an
editor window. After `sbx-ahp token --rotate`, update `connectionToken` and
reload the window.

A token in a URL can end up in proxy logs, so use `--allow-query-token` only on
loopback, over TLS, or through a tunnel you control.

To connect over `wss://`, give sbx-ahp a certificate that macOS trusts; VS
Code refuses a self-signed one without asking. [mkcert](https://github.com/FiloSottile/mkcert)
creates one for loopback:

```sh
mkcert -install
mkcert -cert-file ~/.config/sbx-ahp-cert.pem -key-file ~/.config/sbx-ahp-key.pem localhost 127.0.0.1
sbx-ahp serve --allow-query-token --allow-origin vscode-file://vscode-app \
  --tls-cert ~/.config/sbx-ahp-cert.pem --tls-key ~/.config/sbx-ahp-key.pem
```

Then set `"address": "wss://127.0.0.1:8765/ahp"`. To connect from another
machine, see [Reaching sbx-ahp from another machine](#reaching-sbx-ahp-from-another-machine).

## Cloud sandboxes

`serve --cloud` adds your cloud sandboxes to the local ones; add
`--local=false` to expose only cloud sandboxes, for example on a machine
without `sbx`. Cloud access needs a Docker personal access token in a file
that only you can read:

```sh
install -m 600 /dev/null ~/.config/sbx-ahp-pat   # then paste the token into it
sbx-ahp serve --cloud --cloud-username <docker id> --cloud-pat-file ~/.config/sbx-ahp-pat
```

The token controls your whole cloud account; sbx-ahp never logs it.

While a cloud sandbox has an open session or a running terminal, sbx-ahp renews
its deadline to `--cloud-keepalive` from now, every third of that time. It
stops renewing once no client has acted on the sandbox for
`--cloud-idle-limit`. Renewal replaces the deadline, so a sandbox created with
a longer timeout gets the keep-alive deadline once a session opens. A sandbox
that times out is treated like one that stopped: its sessions and terminals
end.

## Reaching sbx-ahp from another machine

sbx-ahp listens on loopback by default. `--listen HOST:PORT` takes one address:
an interface's IP, such as your LAN address, or `0.0.0.0:8765` (`[::]:8765`
with IPv6) for every interface. Any address that is not loopback also needs
`--allow-remote`. Anyone who can reach the port and holds the token controls
the exposed sandboxes, so bind the narrowest interface that works.

Serve TLS so the token is encrypted on the network. The certificate must name
the address clients dial, and each client machine must trust it. With mkcert:

```sh
mkcert -install
mkcert -cert-file ~/.config/sbx-ahp-cert.pem -key-file ~/.config/sbx-ahp-key.pem \
  localhost 127.0.0.1 <LAN IP or host name>
sbx-ahp serve --listen 0.0.0.0:8765 --allow-remote \
  --allow-query-token --allow-origin vscode-file://vscode-app \
  --tls-cert ~/.config/sbx-ahp-cert.pem --tls-key ~/.config/sbx-ahp-key.pem
```

On each client machine, add `rootCA.pem` from the directory that
`mkcert -CAROOT` prints to the system trust store (Keychain Access on macOS),
then connect to `wss://<LAN IP or host name>:8765/ahp`. A LAN address from
DHCP can change and then no longer match the certificate; reserve it in your
router or use a stable host name. macOS may ask once whether `sbx-ahp` may
accept incoming connections.

`--allow-remote` without `--tls-cert` sends the token in clear text; sbx-ahp
warns when it starts that way.

Instead of TLS, a tunnel keeps sbx-ahp on loopback:

- SSH: `ssh -L 8765:127.0.0.1:8765 <your machine>`, then connect to
  `ws://127.0.0.1:8765/ahp` on the other machine.
- Tailscale: `tailscale serve --bg 8765` serves it over HTTPS inside your
  tailnet.
- A reverse proxy that terminates TLS and forwards to `127.0.0.1:8765`.

## What sbx-ahp v1 does not do

Writing files and reporting file changes (listing folders, resolving paths,
reading files and watches are served; watches report no changes), changesets, automations, model selection,
message queues, MCP server management, attachments, sessions that survive a
restart, and sandboxes that declare more than one ACP agent. Agent questions
are supported as forms; questions that ask the user to open a URL are refused.

## Development

```sh
scripts/check.sh                                   # what CI runs
go test -tags e2e -timeout 15m ./test/e2e/...      # against your real sbx
```

The end-to-end test creates a sandbox through the SDK, stages a scripted fake
agent in it, runs `sbx-ahp serve`, and deletes the sandbox. It skips when
another `sbx-ahp serve` is running. Set `SBX_AHP_E2E_KIT` to choose the
sandbox's kit. Set `SBX_AHP_E2E_CLOUD_USERNAME` and `SBX_AHP_E2E_CLOUD_PAT_FILE`
to run it against the cloud as well; its cloud sandbox deletes itself after 30
minutes.

## License

Apache-2.0. See [LICENSE](LICENSE).
