module github.com/cdupuis/sbx-ahp

go 1.27.0

toolchain go1.27.5

require (
	github.com/coder/acp-go-sdk v0.20.0
	github.com/coder/websocket v1.8.15
	github.com/docker/sandbox-kit-spec/v3 v3.0.0-m.14
	github.com/docker/sandbox-sdk/go v0.0.0-20261210174137-a6aa74e593ba
	github.com/microsoft/agent-host-protocol/clients/go v1.1.0
)

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/apapsch/go-jsonmerge/v2 v2.0.0 // indirect
	github.com/distribution/reference v0.6.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/oapi-codegen/runtime v1.10.0 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/term v0.48.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/docker/sandbox-sdk/go => github.com/mdelapenya/sandbox-sdk/go v0.0.0-20261216165532-9b5f92fb8f10
