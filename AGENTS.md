# AGENTS.md

## Project Overview

`mcp-proxy` is a Go binary that acts as an HTTP gateway for MCP (Model Context Protocol) servers. It connects to one or more upstream MCP backends (via stdio subprocess, SSE, or streamable-HTTP) and re-exposes each as its own HTTP endpoint on a single shared HTTP server. The primary use-case is running local stdio-based MCP servers and making them accessible over a network.

The entire project is a single Go package (`package main`) spread across five files — there are no sub-packages, no internal libraries, and no tests.

---

## Commands

```bash
# Build for current platform (CGO_ENABLED=0 always, output goes to ./build/)
make build

# Cross-compile for Linux x86-64
make buildLinuxX86

# Format, vet, lint, and tidy (requires golangci-lint and nilaway on PATH)
make format

# Run directly
go run . -config config.json

# Build Docker image and push (multi-arch)
make buildImage
```

`BuildVersion` is injected at build time via `-ldflags "-X main.BuildVersion=<git-short-sha>@<unix-ts>"`. Dev builds get `"dev"`.

Releases are produced by GoReleaser on tag push via `.github/workflows/goreleaser.yml`.

---

## Architecture & Data Flow

```
main() → load() → startHTTPServer()
                     │
                     ├── for each mcpServers entry:
                     │     newMCPClient()   → wraps mark3labs/mcp-go client
                     │     newMCPServer()   → wraps mark3labs/mcp-go SSEServer or StreamableHTTPServer
                     │     mcpClient.addToMCPServer()
                     │       ├── initialize upstream client
                     │       ├── paginate + register: tools, prompts, resources, resource templates
                     │       └── (SSE/streamable only) start 30s keepalive ping goroutine
                     │     httpMux.Handle("/<baseURL.path>/<name>/", middlewareChain(server.handler))
                     │
                     └── http.Server on config.McpProxy.Addr
```

Each upstream MCP server gets its own sub-path on the shared mux. The route is always `/<baseURL.path>/<clientName>/` (trailing slash enforced, leading slash enforced).

---

## File Responsibilities

| File | Purpose |
|---|---|
| `main.go` | CLI flags, entry point only |
| `config.go` | Config structs (V2 current), `load()`, config provider (file or HTTP URL) |
| `config_deprecated.go` | V1 structs and `adaptMCPClientConfigV1ToV2()` migration |
| `client.go` | `Client` (upstream MCP client wrapper), `Server` (per-endpoint server+handler), all MCP capability registration |
| `http.go` | HTTP mux setup, middleware (auth, logger, recover), graceful shutdown |

---

## Configuration

### V2 Format (current)

```json
{
  "mcpProxy": {
    "baseURL": "https://mcp.example.com",
    "addr": ":9090",
    "name": "MCP Proxy",
    "version": "1.0.0",
    "type": "streamable-http",
    "options": {
      "panicIfInvalid": false,
      "logEnabled": true,
      "authTokens": ["token1"]
    }
  },
  "mcpServers": {
    "<name>": { ... }
  }
}
```

V1 used `"server"` / `"clients"` top-level keys. The loader auto-migrates V1→V2 transparently via `adaptMCPClientConfigV1ToV2`.

### Client transport type detection

Transport type is inferred from the client config fields, not just `transportType`:
- `command` present (or `transportType: "stdio"`) → stdio subprocess
- `url` present + `transportType: "streamable-http"` → streamable-HTTP client
- `url` present, any other `transportType` (including absent) → SSE client

**Default server type** (`mcpProxy.type`) is `"sse"` when omitted.

### Options inheritance

`mcpProxy.options` values cascade down to each client unless the client explicitly overrides them:
- `panicIfInvalid` and `logEnabled` use `optional.Field[bool]` — only absent fields are inherited (zero-value `false` does NOT override parent).
- `authTokens` slice is inherited if the client's `authTokens` is nil.

### Tool filtering

The `buildToolFilter()` function in `client.go` supports four filtering modes:

- **`allow`**: Only tools whose names are in the filter list are registered
- **`block`**: Tools whose names are in the filter list are excluded
- **`allow_reg`**: Only tools matching any regex pattern in the filter list are registered
- **`block_reg`**: Tools matching any regex pattern in the filter list are excluded

`toolFilter.mode` is lowercased before comparison. An unrecognized mode silently disables filtering (all tools pass through) — this is logged but not an error.

For regex modes (`allow_reg` and `block_reg`):
- Regex patterns are compiled upfront when the filter is built
- Invalid regex patterns are logged and skipped (not treated as errors)
- Each tool name is tested against all compiled patterns
- For `allow_reg`, the tool passes if it matches **any** pattern
- For `block_reg`, the tool is blocked if it matches **any** pattern

### Config loading

- Default path: `config.json` in CWD.
- Accepts a local file path or an HTTP/HTTPS URL.
- `--expand-env=true` (default): `$VAR` / `${VAR}` are expanded from environment before JSON parse.
- URL configs support `--http-headers "Key1:Value1;Key2:Value2"` and `--insecure` (skips TLS verification).

---

## Non-obvious Gotchas

- **No tests exist.** There is no `*_test.go` file anywhere. Verification is manual.

- **Stdio clients don't call `client.Start()`** — `needManualStart` is false for stdio; the mcp-go library handles process lifecycle internally. SSE and streamable-HTTP clients set `needManualStart = true` and must call `Start()` before `Initialize()`.

- **Prompts/resources/resource-templates errors are silently swallowed.** Only `addToolsToServer` propagates errors; the other three use `_ = c.add...()`. A backend that fails to list prompts will not prevent the client from being registered.

- **`panicIfInvalid`** controls whether a client initialization failure aborts the whole process. When false (default), a failing upstream is logged and skipped; the proxy continues serving other clients.

- **Route trailing slash:** The mux path is always normalized to have both a leading and trailing slash. This matters when configuring clients that need to know their endpoint URL.

- **Ping goroutine**: SSE and streamable-HTTP clients run a keepalive goroutine (`startPingTask`) that pings every 30 seconds. Ping failures are logged with an incrementing count but do not terminate the connection or restart the client.

- **`optional.Field[bool]`** (from `github.com/tbxark/optional-go`): distinguishes "not set" from `false`. Use `.OrElse(defaultVal)` to read, `.Present()` to check presence. Do not treat it like a plain `bool`.

- **`errgroup` is used for client init** but all errors from the goroutines are handled by checking `PanicIfInvalid` inside the goroutine — `errorGroup.Wait()` itself only returns an error if `PanicIfInvalid` is true and init fails.

- **The `format` Makefile target runs tests** (`go test ./...`) as part of the formatting pipeline. Running `make format` is therefore not a pure formatting operation.

---

## Dependencies

| Package | Role |
|---|---|
| `github.com/mark3labs/mcp-go` | MCP protocol client + server (SSE, streamable-HTTP, stdio) |
| `github.com/go-sphere/confstore` | Config loading from file/URL with codec + env-expand support |
| `github.com/tbxark/optional-go` | `optional.Field[T]` — distinguishes absent vs zero-value in config |
| `golang.org/x/sync/errgroup` | Concurrent client initialization with first-error propagation |
