# sbx-ahp

`sbx-ahp` serves the [Agent Host Protocol](https://github.com/microsoft/agent-host-protocol)
(AHP) for the ACP agents in your local [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/).
A remote AHP client can list the running sandboxes, chat with each one's agent,
answer its permission prompts and questions, and open a shell in it.

It runs on the same machine as `sbx`, speaks AHP over WebSocket to clients, and
speaks ACP to each sandbox's agent through the local `sandboxd` API.

## Install

```sh
GOPRIVATE=github.com/cdupuis go install github.com/cdupuis/sbx-ahp/cmd/sbx-ahp@latest
```

## License

Apache-2.0. See [LICENSE](LICENSE).
