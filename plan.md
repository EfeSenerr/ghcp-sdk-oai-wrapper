# Copilot bridge fork — streaming fixes plan

Last updated: 2026-06-12

## Goal

Fix sub-agent streaming UX and long-running request truncation in the
OpenAI-compatible streaming handler (`internal/handler/chat.go` `handleStreaming`),
then deploy to the cloud `copilot-bridge` Container App.

## Problems reported

1. Sub-agent dropdowns rendered but showed only the opening line, not full findings.
2. Long single requests (multi-sub-agent research) stopped after ~10 min with
   `TransferEncodingError: Not enough data to satisfy transfer length header`.
3. After (1)/(2) work: main-agent answer sometimes stopped mid-response with no error.
4. After (3): xhigh/high reasoning still stopped at ~15 min (medium reasoning worked).

## Root causes & fixes (three stacked caps — each fix exposed the next)

- [x] **Sub-agent dropdown capture.** Handler skipped a sub-agent final
  `AssistantMessageData` once deltas were seen; post-tool findings arrive as a final
  with no deltas and were dropped. Fix: commit every complete sub-agent final `Content`
  to a per-agent transcript (in order); in-flight deltas are a fallback only.
- [x] **`WriteTimeout: 10m` (`cmd/server/main.go`).** Go `http.Server.WriteTimeout`
  is an absolute write deadline never reset by SSE heartbeats — it cut the chunked body
  at 10 min. Fix: `WriteTimeout: 0`; `ReadTimeout`→`ReadHeaderTimeout: 30s`.
- [x] **Main-agent dropped-final.** Main final was gated behind a session-global
  `!gotDelta`, so a post-tool answer after a streamed intro was swallowed. Fix: track
  per-message streamed bytes (`mainLiveLen`), emit only the un-streamed tail of each
  final.
- [x] **15-min wait-loop deadline.** `time.After(15 * time.Minute)` killed actively
  running xhigh tasks. Fix: inactivity watchdog — `lastActivityNano` updated on every
  SDK event (not heartbeat writes); abort only after `idleTimeout` (10 min) of true
  silence; `absoluteMax` (60 min) ceiling; `finishOnTimeout` flushes dropdowns + final
  chunk + `[DONE]` for a clean close.

## Validation

- [x] `go vet` + `go test ./internal/handler/ ./internal/oai/` green (run in
  `golang:1.25-alpine` container; host has no Go).
- [x] Local container `copilot-bridge-test` (`4141:8080`) — sub-agent dropdowns show
  full multi-section findings.
- [x] Confirmed in real Open WebUI: medium AND xhigh reasoning complete; deep
  multi-sub-agent xhigh run no longer stops at 15 min. Bridge logs show no
  timeout/idle warnings.

## Deploy to cloud

- [x] Built image, pushed to ACR `openwebuiacrefe0l0xjerq`, updated `copilot-bridge`
  Container App (`openwebui-resourcegroup`, Sweden Central). **Done 2026-06-12:**
  image `copilot-bridge:tools-202606121507`, revision `copilot-bridge--0000004`
  (Healthy, 100% traffic). Recorded in `docs/openwebui-azure-architecture.md` (open-webui repo).

## Notes

- No host restart was ever needed; the local container was rebuilt + redeployed for
  each change. The cloud app was untouched until the deploy step above.
