# CLAUDE.md

## Build & Test

```bash
make build          # Build binary to bin/
make test           # Unit tests (go test ./...)
make lint           # Runs go vet
make run            # Build and run the server
```

## Release Process

- Releases are triggered by pushing a `v*` tag (e.g., `v0.2.1`).
- **Bug fixes after a release MUST use a new patch version.** Never retag an existing version that was already published. If v0.2.0 was released and a bug is found, the fix goes into v0.2.1. This applies even if the bug was discovered minutes after release.
- The release pipeline runs: validate (build+test+lint) -> binaries (4 platforms) -> docker (multi-arch + trivy + cosign) -> helm -> github-release.
- The Trivy scan and cosign signing steps are non-blocking (`continue-on-error: true`) because they depend on external infrastructure.

## Commit Identity

- Commit with the locally configured git identity. **Never** set or override `user.name`/`user.email` (no `git config user.*`, no `git -c user.email=…`, no `--author`, no `GIT_AUTHOR_*`/`GIT_COMMITTER_*` env vars).
- Never invent emails such as `<login>@users.noreply.github.com` or `@example.com`: GitHub attributes legacy noreply addresses to whichever account owns that login. CI rejects such commits.
- `.mailmap` maps historical identities; keep it.

## Architecture

Dual-mode HTTP server wrapping the GitHub Copilot SDK:

- `--mode openai` (default): OpenAI-compatible endpoints (`/v1/chat/completions`, `/v1/models`)
- `--mode ollama`: Ollama-compatible endpoints (`/api/chat`, `/api/generate`, `/api/tags`, etc.)

Both modes share the same Copilot SDK backend via `internal/copilot.Client.NewChatSession()`.

### Package Isolation Rule

`internal/ollama/` must NOT import `internal/oai/` or `internal/handler/` (and vice versa). Each API surface is self-contained. Shared logic lives in `internal/copilot/`.

## Key Conventions

- Zero external frameworks (stdlib + Copilot SDK only)
- Handlers are factory functions returning `http.HandlerFunc`
- Structured logging with `log/slog` (JSON output)
- Configuration via env vars; CLI flags (`--host`, `--port`, `--mode`, `--default-model`) override env vars
- `internal/observe` records request metadata only (never prompts/responses/tool arguments); `internal/admin` is loopback-only and requires both `ADMIN_ADDR` and `ADMIN_TOKEN`
- macOS app "Copilot Model Bridge" lives in `macos/` (SwiftUI + `GHCPCore` package, XcodeGen, Sparkle updates). Run `make mac-test`; the Raycast integration is opt-in and must not read/write Raycast files while disabled
- macOS release is local, after the tag's release.yml run: `macos/scripts/release.sh X.Y.Z` (signs, notarizes, uploads DMG/zip/appcast, updates `olohmann/homebrew-tap`). Never ship a tag without running it, or Sparkle's latest appcast disappears. See `docs/macos-release.md`
- Landing page: `site/` → GitHub Pages (`pages.yml`), domain copilot-model-bridge.lohmann.io; screenshots via `macos/scripts/render-screenshots.sh`
- Requests without a `model` use `DEFAULT_MODEL` (default `claude-haiku-5.5`)
- Docker runtime image (this fork): `node:22-slim` with bash/git/wget, because the fork enables the Copilot CLI's built-in tools (the shell tool needs a shell). Upstream ships distroless `gcr.io/distroless/cc-debian13` (glibc required by the Copilot CLI native binary; Alpine/musl does NOT work). The CLI's native binary is extracted from `@github/copilot-linux-<arch>` at build time. Health checks use `/server --healthcheck`.
