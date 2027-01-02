# Working on xiaozhi-go

Use Go 1.26+ from the repository root. Keep the ESP32 server buildable as a
single pure-Go binary for Linux ARM. Keep upstream implementations out of this
clean-room rewrite.

## Code discovery

<!-- codebase-memory-mcp:start -->
Start with codebase-memory-mcp. If the repository is unindexed, run
`index_repository`. Use `search_graph` for symbols, `trace_path` for callers,
`get_code_snippet` for source, `query_graph` for complex relationships and
`get_architecture` for an overview. Use text search for literals, configuration,
non-code files or gaps in graph results.
<!-- codebase-memory-mcp:end -->

<!-- CODEGRAPH_START -->
If `.codegraph/` exists, also use `codegraph_explore` or `codegraph explore`
before searching or reading code directly. Otherwise skip CodeGraph.
<!-- CODEGRAPH_END -->

## Making changes

- `cmd/xiaozhi-go` starts `internal/app`. WebSocket (`internal/server`) and
  MQTT+UDP (`internal/mqttudp`) share the voice pipeline in `internal/session`.
  Keep wire formats in `internal/protocol` compatible with [the firmware protocol](docs/PROTOCOL.md).
- Keep session state transitions in the event loop. Preserve turn cancellation
  and turn ID checks so aborted replies cannot play audio or enter history.
  See [the architecture guide](docs/ARCHITECTURE.md).
- For config changes, update `internal/config`, its tests and
  `configs/config.example.yaml` together. Mask new secrets in admin output.
  Existing sessions keep their configuration snapshot after reload.
- Keep documentation in sync with behavior. When adding or changing a feature,
  public contract, configuration option, protocol message, or deployment step,
  update the affected docs in the same change: `README.md`, `README.ru.md`,
  `docs/PROTOCOL.md`, `docs/ARCHITECTURE.md`, `docs/benchmarks.md`, and
  `configs/config.example.yaml`.

## Run and verify

Copy `configs/config.example.yaml` to `configs/config.yaml` if missing. Use the
`XIAOZHI_*` environment variables listed in the example for secrets. Neither
`configs/config.yaml` nor `data/` is gitignored. Keep both out of commits.

```sh
go run ./cmd/xiaozhi-go -config configs/config.yaml
```

Format changed Go files with `gofmt`. Add regression tests in the affected
package and cover cross-transport behavior in `tests/e2e`. Tests use mock
providers and need permission to bind local sockets. After making changes, run
the linter together with the tests and fix any reported issues.

```sh
CGO_ENABLED=0 go build ./...
go vet ./...
golangci-lint run ./...
go test -race ./...
```

Keep `CGO_ENABLED=0` scoped to the build. The race detector requires CGO.
For load measurements, run `XIAOZHI_LOAD_TEST=1 go test ./tests/load -run TestLoad -v -timeout 300s`.
