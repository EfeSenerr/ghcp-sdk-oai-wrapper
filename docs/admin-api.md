# Admin API

The admin API gives a local supervisor visibility into the proxy. It is how the macOS
menu bar app gets its data. The API is **off by default**, and it runs on its own
listener, never on the public API port.

## Enabling

```bash
ADMIN_ADDR=127.0.0.1:0 ADMIN_TOKEN="$(openssl rand -hex 32)" ghcp-sdk-oai-wrapper
```

- Set `ADMIN_ADDR` and `ADMIN_TOKEN` together. Setting only one is a startup error.
- `ADMIN_ADDR` must be a loopback address (`127.0.0.1`, `::1`, or `localhost`).
  Other addresses are a startup error.
- Port `0` picks a free port. The server logs the address it actually uses:
  `{"msg":"admin API starting","addr":"127.0.0.1:54321"}`.
- Every request needs an `Authorization: Bearer <ADMIN_TOKEN>` header and a
  loopback `Host` header. Checking the `Host` header blocks DNS-rebinding attempts
  from browsers.
- Copilot health (auth status and quota) is refreshed every minute, and only
  while the admin API is enabled.

## Privacy

The recorder keeps **metadata only**: client label, model, timing, tool **names**,
token usage, HTTP status, and error messages. It never stores prompts, responses,
tool arguments, tool results, or the raw `User-Agent` header. It holds the last 500
requests in memory, and that history is lost when the process exits.

## Endpoints

All responses are JSON. Timestamps use RFC 3339.

| Method and path | Description |
|---|---|
| `GET /admin/v1/status` | Version, mode, listen address, PID, uptime, parked tool sessions, in-flight count, and Copilot health |
| `POST /admin/v1/health/refresh` | Same as `status`, but refreshes Copilot health first |
| `GET /admin/v1/requests?limit=N` | Recent request records, newest first, in-flight requests included. Default 100, maximum 500 |
| `GET /admin/v1/stats` | Totals, per-model aggregates (requests, errors, tool rounds, p50/p95 latency, usage), and per-client counts |
| `GET /admin/v1/events` | Server-Sent Events: one `data: {"type":…,"record":…}` line per change, with a `: ping` comment every 15 s |

### Request record

```json
{
  "id": "9f2c41d07a3b8e65",
  "api": "openai",
  "endpoint": "/v1/chat/completions",
  "client": "Raycast",
  "model": "claude-sonnet-5.5",
  "stream": true,
  "reasoning_effort": "high",
  "tool_resume": true,
  "tool_calls": ["clipboard__copy-to-clipboard"],
  "start": "2026-11-30T21:04:10.5Z",
  "first_token_ms": 420,
  "duration_ms": 3400,
  "status": 200,
  "outcome": "tool_calls",
  "usage": {"input_tokens": 1200, "output_tokens": 80, "cache_read_tokens": 0,
            "cache_write_tokens": 0, "reasoning_tokens": 0, "cost": 0}
}
```

`outcome` has one of these values:

| Value | Meaning |
|---|---|
| `in_flight` | The request is still running |
| `success` | The request completed normally |
| `tool_calls` | The model called tools and the session is parked, waiting for results |
| `error` | An SDK error was reported, or the response status was 4xx/5xx |
| `timeout` | The five-minute completion budget expired (HTTP 504) |
| `cancelled` | The client disconnected before the request finished |

Event `type` is `started`, `updated` (first token, tool call, or error), or `finished`.
