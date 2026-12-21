# Troubleshooting

## Common startup errors

- **"control plane API key is required"**
  - Set `CONTROL_PLANE_API_KEY`, set `OPENAI_API_KEY` as a fallback, or use
    `--control-plane.api-key=env:.../file:...`.

- **"tunnel ID is required"**
  - Set `CONTROL_PLANE_TUNNEL_ID` or `--control-plane.tunnel-id=...`.

- **"invalid tunnel ID ... must match tunnel_<32 lowercase letters or digits> or tunnel_<namespace>_<32 lowercase letters or digits>"**
  - Use the complete ID returned by the service. The namespace, when present,
    must be exactly four lowercase ASCII letters or digits.

- **"MCP server URL is required"**
  - Set `MCP_SERVER_URL` or `--mcp.server-url=...`.

## TLS checks and metrics

Run the full client with the same profile, proxy, CA bundle and client
certificates as the deployment. Replace `production` with your profile name.

```sh
tunnel-client doctor --profile production --tls-warn-below=1.3 --explain
```

The warning flag or a [global minimum](configuration.md#outbound-tls-versions)
enables `control_plane_tls` and `mcp_tls_<channel>` checks. A control-plane or
MCP minimum enables the corresponding checks. The TLS probes use a GET for
the main MCP endpoint and HEAD for other HTTPS origins. They send no API
keys and do not poll. An HTTP 401 can still confirm a successful TLS
handshake. A TCP connection alone cannot.

Doctor refuses to probe an HTTPS proxy route that uses a client certificate
for the destination. The proxy could request that certificate during its own
TLS handshake. This diagnostic safeguard does not change runtime behavior.
Verify that the proxy is trusted to receive the certificate before using
that route.

- `WARN` is advisory. Check for an older negotiated version or plaintext HTTP.
- `FAIL` means the probe failed, even if the TCP port was reachable.
- `SKIP` provides no evidence of TLS support.

To verify the remaining paths, start the runtime with the same settings,
confirm polling, make a read-only tool call, and exercise token refresh if
used. This covers calls the preflight does not make, such as Harpoon requests
and workload authentication. Inspect the runtime's Prometheus counters at
`/metrics`.

| Counter | What to check |
| --- | --- |
| `tunnel_client_tls_handshakes_total` | Successful handshakes by `scope` and negotiated `version`. Look for increases with `version="1.2"` before enforcing 1.3. |
| `tunnel_client_tls_handshake_failures_total` | Failed handshakes by `scope`, `reason` and configured `min_version`. Check both proxy and destination TLS settings and certificate trust. |

Check `scope` to distinguish `control_plane`, `mcp`, `harpoon` and
`proxy_health`. The latter covers the full client's checks of HTTPS proxies.
An unset minimum appears as `default`. Failure reasons include
`protocol_version`, `certificate`, `timeout`, `canceled` and `other`.

Counts are per handshake. Multiple requests can reuse one connection, and
an HTTPS proxy can add a second handshake on the same route. The runtime
logs `TLS version below configured warning threshold` once per transport
with `scope`, `negotiated` and `threshold`. The counters keep updating even
when repeated warnings are suppressed.

With a 1.3 minimum, a TLS 1.2-only server fails the handshake before it
receives an HTTP request. The client cannot infer the server's highest
supported version from a failed handshake alone.

## DNS failures and Android / Termux

The first DNS failure on a control-plane transport produces a
`control-plane DNS resolution failed` warning with bounded failure, build,
and resolver-configuration fields. It does not include the queried name,
nameserver address, URLs, or credentials. Existing health categories and poll
errors, such as `network_error`, remain unchanged; inspect the warning for
additional context.

To collect diagnostics, record the version and reproduce the failure using
JSON logs, keeping your usual runtime configuration:

```bash
tunnel-client --version
tunnel-client run --log.level=info --log.format=json
```

Use your installed binary's name (for example, `tunnel-client-runtime`) and
include your usual profile or other run arguments. Share only the
`control-plane DNS resolution failed` JSON record and version output, along
with the Android and Termux versions, Wi-Fi or mobile network, and whether a
VPN or Private DNS is enabled. Other log records can contain deployment
information. The warning appears once per transport; restart the process to
collect a fresh warning after changing settings.

On Android, a Linux binary with cgo disabled can attempt `[::1]:53` because
`/etc/resolv.conf` is missing. Termux's `$PREFIX/etc/resolv.conf` is not read by
that stock Linux binary, and `GODEBUG=netdns=cgo` cannot add native resolver
support to it. Other DNS failures can involve a proxy hostname, network
connectivity, VPN policy, or the system resolver. The warning's `cgo_enabled`
field describes the build, not the active resolver. These diagnostics help
identify the environment; they do not change DNS resolution or establish
Android support.

## macOS Gatekeeper blocks a downloaded archive

Directly downloaded macOS release ZIPs are not currently notarized and can be
blocked by Gatekeeper before `tunnel-client --version` or
`tunnel-client help quickstart` runs. Do not use **Open Anyway**, `xattr`,
or `spctl` to bypass the check.

Use the supported Homebrew installation path instead:

```bash
brew install openai/tools/tunnel-client
tunnel-client --version
tunnel-client help quickstart
```

## Unexpected URLs / 404s

- Ensure `CONTROL_PLANE_BASE_URL` is the host root (for example
  `https://api.openai.com`) and not a pre-prefixed path.

## Authorization failures: identify the failing surface first

A Platform page error and a tunnel-client runtime `401`/`403` are different
failures. `tunnel-client doctor` is a local preflight: it validates config, key
presence, MCP/OAuth reachability, and the local health listener. It does not
query the Platform UI or prove that a key can poll the target tunnel.

- **Platform Tunnels page says "Tunnels access required", "not authorized", or
  that Tunnels Read access is required**
  - This is Platform UI authorization, not a tunnel-client runtime or MCP
    failure. Tunnel permissions are organization-level, not project-level.
  - Select the intended organization. Ask an organization owner or RBAC
    administrator to add you to a role or group with Tunnels **Read** to view
    tunnels, or **Read** + **Manage** to create, edit, or delete them. If no
    matching role exists, they can create one, assign it to a group, and add
    you to that group. Allow up to 30 minutes for a new role assignment to
    propagate, then reload the page.
- **`tunnel-client doctor --explain` fails**
  - Fix the named local preflight check before starting the daemon.
- **`doctor` passes, but `tunnel-client admin tunnels get <tunnel_id>` returns
  `401` or `403`**
  - First identify the credential this probe used. `admin tunnels get` uses
    `--admin-key` or `OPENAI_ADMIN_KEY` when either is configured; only without
    an admin key does it fall back to `CONTROL_PLANE_API_KEY` or
    `OPENAI_API_KEY`. To test the runtime key, leave `--admin-key` and
    `OPENAI_ADMIN_KEY` unset and set `CONTROL_PLANE_API_KEY` to the same key
    used by `tunnel-client run`.
  - If that same runtime key gets `401`/`403`, confirm the tunnel ID and
    organization/workspace association.
- **The same runtime key can read tunnel metadata, but `tunnel-client run` or
  the optional `/ui#logs` panel shows a polling `401`/`403`**
  - Check the runtime key's Tunnels **Use** scope. On a shared tunnel, also
    confirm that the active organization or workspace has **Use** on the tunnel.
- **Platform lists the tunnel, but ChatGPT cannot select it**
  - Check the tunnel workspace ID, connector operator's Tunnels **Read** +
    **Use**, and `/readyz`; this is not proof of a daemon failure.

See [`permissions.md`](permissions.md) for role and group setup.

## Debug why `/readyz` is failing

For component evidence, read the local
[`/health?details=true` or `/health/mcp` snapshot](health.md):

```sh
curl -fsS 'http://127.0.0.1:8080/health?details=true'
curl -fsS 'http://127.0.0.1:8080/health/mcp'
```

- **Live and ready, MCP not observed:** stdio startup skips discovery.
  Health observes ordinary forwarded `initialize`, `server/discover` and
  `tools/list` traffic. Repeated health reads cannot make discovery happen.
- **`tools/list` shows 200 but health shows zero tools:** compare
  [command metrics and same-child evidence](health.md#why-can-toolslist-show-200-while-health-shows-zero-tools).
- **Poll failures:** inspect `control-plane` for completed failures and backoff.
  A current long poll or paused polling under queue pressure is not an outage.
- **Results missing despite successful polling:** inspect `response-delivery`.
  Polls and response uploads can fail independently; a benign 404 completion
  does not mean a new upload was accepted. See
  [upload failures](#http-400-when-posting-an-mcp-response-to-the-control-plane).
- **Backlog:** `queue` depth counts local waiting commands. A full queue means
  backpressure and does not change readiness by itself.
- **Empty queue but work in progress:** inspect `dispatcher` active operations
  and oldest active age. This counts real work, not idle worker goroutines;
  age by itself does not establish that an operation is stuck.
- **Old or partial evidence:** check observation timestamps, child generation,
  and `complete`/`partial`/`limited` fields. Missing names from a partial catalog
  are not proof that the server lacks those tools.

Each component endpoint returns its value at `/health/{component}`. These
snapshots return 200 even for degraded components; use `/readyz` for an HTTP
readiness gate. Older runtimes may return 404 for the new diagnostics.

If you are debugging why `/readyz` is failing or why the client never becomes
"healthy/ready", start here:

- `tunnel-client health --url-file "$health_url_file"` is the
  fastest structured probe when you already have a health URL file from
  `tunnel-client run`; create that path with `mktemp` instead of a fixed
  shared `/tmp` filename.
- `/healthz` is liveness only. A `200 live` response means the process is up.
- `/readyz` includes startup gating:
  - `503 oauth discovery pending` while OAuth discovery is still in flight,
    including startup cycles waiting to retry after timeouts, HTTP 429/5xx, or
    invalid successful metadata responses. A missing metadata URL (HTTP 404)
    does not prevent retrying another candidate that timed out. Discovery and
    polling recover automatically when that endpoint becomes available.
  - `503 oauth discovery failed: ...` when required OAuth discovery reaches a
    permanent failure, such as an untrusted discovery origin.
  - `503 mcp probe failed: ...` when the MCP startup probe fails.
  - `200 ready (mcp initialize requires auth: ...)` when the MCP endpoint is
    reachable but requires auth during `initialize`.
  - `200 ready (mcp startup probe timed out: ...)` when the probe times out but
    startup should continue.
- For a Kubernetes sidecar, Docker Swarm service, or other local listener that
  can bind after `tunnel-client` starts, set `MCP_STARTUP_WAIT_TIMEOUT` to a
  positive duration. During that window, pre-connect DNS not-found (`no such
  host`), `connection refused`, and missing Unix-socket failures keep
  readiness pending and delay the first control-plane poll. If the wait
  expires, the client stops waiting for the MCP probe and keeps `/readyz`
  non-ready. In standard runtimes, unscoped pollers and scopes including Harpoon
  still require successful startup catalog completion before polling. The wait
  does not make DNS failures fatal to the process. If the wait expires,
  restart tunnel-client after the MCP server's name and listener become
  available; the one-time startup probe does not resume.
- If the process is live but `/readyz` stays non-`200`, check logs for:
  - OAuth discovery failures
  - control-plane connectivity errors
  - MCP server connectivity errors
- `tunnel-client health --port 8080` is the quickest loopback check when the
  daemon is bound to the default port.

## HTTP 400 when posting an MCP response to the control plane

A local `tools/call` log with `has_error=false` means the MCP server returned
a JSON-RPC result. Delivery to the caller still depends on a separate
[response upload](protocol.md#posting-a-response). Check
`/health/response-delivery` for changes in `details.accepted` and
`details.terminal_failures`. A later success can replace `details.http_status`.

Find `failed to post response to control plane` in the client logs. An HTTP
`400` with `There was an error parsing the body` does not identify a rejected
field or establish a size limit. The service reports an oversized queued
response as `413 request_body_too_large`. The tool may already have run, so
check for side effects before repeating the call.

When contacting support privately, include the UTC timestamp, client version,
HTTP status and, if present, `tunnel_request_id` from that failure record.
This is the last `X-Request-Id` the client received for that upload. A poll
has its own ID. The queue's `request_id`, the caller's `cmd_request_id` and
the JSON-RPC `rpc_request_id` identify different steps. Keep IDs out of
public reports and leave raw HTTP logging off. Do not share payloads,
credentials or full logs.

## OAuth challenge probes return 415 or 405

For a Streamable HTTP main MCP binding, startup OAuth discovery first sends an
empty `POST` to the configured MCP URL. It looks for a `401` response with a
`WWW-Authenticate` Bearer challenge whose `resource_metadata` value is an
absolute URL. If the POST does not yield that challenge, it attempts `GET` at
the same MCP URL within the same bounded probe window. It then builds a list of
metadata candidates: the advertised URL when one was found, followed by
well-known protected-resource metadata URLs derived from the MCP path and
origin root.

The challenge POST sets `Accept: application/json` but does not itself set
`Content-Type`. A server that requires JSON Content-Type for POST can return
`415 Unsupported Media Type`; a server that does not support GET at its MCP URL
can return `405 Method Not Allowed`. If both challenge attempts fail this way,
discovery can continue with the well-known metadata candidates. The fallback
can still fail. Apply this interpretation only to challenge probes at the MCP
URL; metadata requests and forwarded MCP commands have their own failure
handling.

Keep these responses as diagnostic evidence. Do not use an individual
challenge response alone to decide that the MCP server process has failed. See
[Supervising startup](health.md#supervising-startup) for the liveness, readiness,
and polling decisions. Runtimes with
[OAuth startup probe observations](health.md#inspect-oauth-startup-probes) expose
the method, response status, and disposition while discovery is in progress.
Match `response_request_id` to server logs when the server records that same ID.

[Static discovery/probe headers](configuration.md#mcp-server) can group these
requests in server logs, but also cover other discovery and startup traffic.
Correlate live requests with client and server logs before attributing a 415 or
405 to tunnel-client startup discovery.

## OAuth token exchange or refresh fails after successful discovery

[`/health/oauth`](health.md#read-the-oauth-startup-outcome) reports startup
discovery. It can show `complete` and `ok` even when a later token POST fails.
Harpoon blocks redirects such as HTTP 307 from a tunneled token endpoint to
an unregistered URL, even if only the path changes on the same origin.

Check the client's INFO logs during the exchange or refresh for
`harpoon request failed` with the token endpoint's `target_label`, method
`POST`, and `redirect_reason`. Look for `path_mismatch` in
`redirect_mismatch_kind`. A separate test POST can behave differently.
Keep raw HTTP logging off and omit URLs, headers, and bodies from reports.

If confirmed, have the authorization server advertise a `token_endpoint` that
accepts the POST directly over HTTPS. Keep certificate verification enabled.
[OAuth forwarding origins](configuration.md#oauth-forwarding-origins) apply
only to discovered endpoints. There is no OAuth-only redirect exception.
Adding the destination with `--harpoon.target` makes it available for general
HTTP requests through `call_target`.

## Export recent logs

The full client leaves the [admin UI](configuration.md#embedded-web-ui) and
log export off by default. If `/readyz` works but `/ui` and `/api/logs/export`
return 404, check whether you enabled the UI and configured a path prefix.
For a troubleshooting session, add `--admin-ui.enabled` to your usual
`tunnel-client run` command. The in-memory log buffer starts with that process.
Use the previous process's own logs for earlier events.

- The admin UI logs panel can download a redacted support archive from
  `/api/logs/export?minutes=30`.
- To save the same archive into the current working directory without using a browser:

```bash
curl -fsSJO "http://127.0.0.1:8080/api/logs/export?minutes=30"
```

- To capture one archive every five minutes until stopped:

```bash
while :; do
  curl -fsSJO "http://127.0.0.1:8080/api/logs/export?minutes=30"
  sleep 300
done
```

- The archive contains `manifest.json`, `README.txt`,
  `tunnel-client.logs.ndjson`, `tunnel-client.metrics.prom`,
  `admin/status.json`, `admin/system.json`, and `admin/oauth.json`.
- `tunnel-client.metrics.prom` is a point-in-time Prometheus text snapshot
  captured from `/metrics` at export time.
- The `admin/*.json` files are point-in-time copies of `/api/status`,
  `/api/system`, and `/api/oauth` at export time, so support can review the
  configured `tunnel_id`, process-scoped `client_instance_id`, route state,
  probe status, and OAuth discovery state alongside the log stream.
- The archive is redacted before it is returned.

## Connector setup and runtime pitfalls

- **ChatGPT connector setup cannot discover tools**
  - Keep `tunnel-client run ...` running while creating or testing the connector.
    The remote tunnel object can exist even when no local runtime is polling it.
  - Confirm the connector selected the same `CONTROL_PLANE_TUNNEL_ID` that the
    daemon is using.
  - Check `/readyz`, not only `/healthz`; liveness does not prove MCP probing or
    OAuth discovery finished.

- **Connector URL returns 404 or does not stream on GET**
  - Connector MCP traffic is POST-based JSON-RPC. GET requests to `/v1/mcp/...`
    are not a diagnostic SSE stream.
  - If client logs show doubled paths, set `CONTROL_PLANE_BASE_URL` to the host
    root, for example `https://api.openai.com`, not a `/v1/tunnels/...` URL. <!-- citadel-ignore: public endpoint example for external tunnel-client config -->

- **`unsupported_channel` from the connector path**
  - The incoming command named a channel that is not configured. Add a
    channel-qualified `--mcp.server-url` / `--mcp.command` entry, or update the
    product configuration to send `main`.
  - For `harpoon`, register at least one `--harpoon.target` / `HARPOON_TARGETS`
    entry. Harpoon intentionally stays unroutable with an empty target registry.

- **OAuth-protected connector succeeds locally but fails in product**
  - The MCP server can stay private, but the authorization server itself is not
    automatically tunneled. It must be reachable wherever the OAuth browser flow
    and metadata fetches require it.
  - Issuer mismatch diagnostics are allowed for external enterprise IdPs; focus
    first on wrong URLs, unreachable metadata endpoints, or missing
    `Authorization` forwarding.

See [`connectors.md`](connectors.md) for the full connector request lifecycle,
channel routing model, and environment-variable checklist.

## MCP connectivity issues

- Verify `MCP_SERVER_URL` is reachable from where `tunnel-client` runs.
- If your MCP server uses a private CA, ensure the OS/container trust store includes it.
- Consider temporarily enabling `--log.http-raw-unsafe` and
  `--log.level=debug` in a controlled environment to debug handshake issues.

## Harpoon channel disabled (`unsupported_channel`)

- `harpoon` commands return `unsupported_channel` when there are no registered
  Harpoon targets.
- Confirm you have configured at least one `--harpoon.target` or
  `HARPOON_TARGETS` entry and that it passes validation.

## Repeated MCP initialization before tool calls

The MCP caller decides when to start or continue a session. For stateful
Streamable HTTP, the server returns `Mcp-Session-Id` and the caller sends
it on later requests in that session. The dispatcher forwards each queued
command, including a fresh handshake if the caller sends one. Never
configure a fixed session ID across callers.

For a short, controlled test, add `--log.format=json`, `--log.level=debug`,
`--log.http-raw-unsafe=false` and `--log.file=client.jsonl` to your usual
run command. Use a new file in a private directory. From one caller, make
several read-only calls in sequence on the main channel. This filter shows
dispatcher completions logged after response upload. A request that reached
the MCP server can be missing here if its upload failed.

```sh
jq -c '
  select(.component == "dispatcher" and .channel == "main" and .status_code)
  | select(.rpc_method | IN("initialize", "tools/call", "server/discover"))
  | {time, rpc_method, status_code, failure_source, rpc_error_code}
  | with_entries(select(.value != null))
' client.jsonl
```

- An `initialize` row just before `tools/call` can come from another caller
  or from a caller probing the transport. Concurrent requests can finish
  out of order.
- The client's own HTTP startup probe can try `server/discover` and fall
  back to `initialize` outside the dispatcher. The filter omits this probe
  and `notifications/initialized` acknowledgments.
- On HTTP 400, use `rpc_method` to tell whether discovery (`server/discover`)
  or a tool request (`tools/call`) failed. A forwarded JSON-RPC error can
  include a numeric `rpc_error_code` even when `failure_source` is absent.
- For stdio, compare `details.child_generation` and
  `details.initialize_epoch` in [`/health/mcp`](health.md) between calls.
  A rising epoch with the same generation means the same child received
  another initialization attempt.

Compare the sequence with server timings and the caller's elapsed time.
Tool execution time excludes setup and delivery. For sampled requests,
[local tracing](configuration.md#local-tracing) can help separate MCP work
from response uploads. Keep raw logs private and share only the filtered
fields, transport and versions.

## Performance / backlog

- Increase `--mcp.max-concurrent-requests` / `MCP_MAX_CONCURRENT_REQUESTS` to
  raise active MCP execution concurrency, but only if the MCP server can safely
  handle the additional parallelism. When every worker is busy, the dispatcher
  removes one command from the local queue and waits for a worker slot. It does
  not drain another command until a slot is free.
- Increase `--control-plane.max-inflight` /
  `CONTROL_PLANE_MAX_INFLIGHT_REQUESTS` only to increase the local prefetch
  backlog. It does not increase MCP execution concurrency. A full buffer pauses
  polling until a queue slot is free; each poll requests at most `25` commands.
- Account for both independent limits when sizing the process. With the
  defaults, tunnel-client can hold up to `10` active MCP requests, `20` commands
  in the local queue, and one dispatcher-held command waiting for a worker
  slot.
