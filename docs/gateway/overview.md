# Gateway Overview

> [!WARNING]
> The `/rpc` JSON-RPC compatibility endpoint follows a phase table in
> `gateway/compat/deprecations.yaml` (`currentPhase: phase-a`); see
> [Compatibility mode](#compatibility-mode) and the
> [JSON-RPC decommission timeline](../migrate/deprecation-timeline.md).

`cmd/gateway` is an HTTP reverse proxy built on `chi`. It authenticates and
rate-limits requests, then forwards them to backend services selected by URL
prefix. Source: `cmd/gateway/main.go`, `gateway/routes/router.go`.

## Routes

The route table is hard-coded in `cmd/gateway/main.go`. The route prefix is
stripped from the path before the request is proxied (`gateway/routes/proxy.go`).

| Prefix | Backend | Bearer token | Required scope | Rate-limit key |
| ------ | ------- | ------------ | -------------- | -------------- |
| `/v1/lending` | `lendingd` | required | `lending` | `lending` |
| `/v1/swap` | `swapd` | required | `swap` | `swap` |
| `/v1/gov` | `governd` | required | `gov` | `gov` |
| `/gov.v1.Msg` | `governd` | required | `gov` | `gov` |
| `/gov.v1.Query` | `governd` | none | none | `gov` |
| `/v1/transactions` | `consensusd` | required | none | `consensus` |
| `/v1/consensus` | `consensusd` | none | none | `consensus` |
| `/consensus.v1.ConsensusService` | `consensusd` | none | none | `consensus` |

Other endpoints served by the gateway itself:

- `GET /healthz` returns `200 ok`.
- `GET /metrics` serves the gateway's Prometheus registry (see Observability). With
  authentication on it needs a bearer token whose scope claim carries
  `metrics:read`; a token for a service route is refused with `403`.
- `/rpc` is registered only when the compatibility dispatcher is enabled (see
  Compatibility mode).

Three prefixes have dedicated handlers in front of the generic proxy:

- `/v1/lending`: `GET /markets`, `POST /markets/get`, `POST /positions/get`,
  `POST /supply`, `POST /withdraw`, `POST /borrow`, `POST /repay`,
  `POST /collateral/deposit`, `POST /collateral/withdraw`, `POST /liquidate`.
  These call the lending service over gRPC (`gateway/routes/lending.go`).
- `/v1/transactions`: `POST /send`. See
  [Transaction submission via the gateway](./transactions.md).
- `/v1/consensus`: `GET /wallet/escrows/{escrowID}`
  (`gateway/routes/wallet.go`). Every other path under this prefix is proxied.
  The escrow route makes two JSON-RPC calls to the node (`escrow_get`, then
  `identity_reverse`) and sends each one the same appended `X-Forwarded-For`
  header as the transaction route, so a node needs the proxy settings described
  in [Transaction submission via the gateway](./transactions.md).

The four backend names `lendingd`, `swapd`, `governd` and `consensusd` are all
required. This repository builds `lendingd`, `governd`, `consensusd` and `p2pd`;
it contains no binary, chart or compose service for `swapd`, so the `/v1/swap`
route and the `swapd` default endpoint have no backend here. The name is
a literal identifier in `cmd/gateway/main.go` and must be used as the
`services[].name` key.

## CORS

Every response carries `Access-Control-Allow-Origin: *`,
`Access-Control-Allow-Methods: GET, POST, OPTIONS`,
`Access-Control-Allow-Headers: Content-Type, Authorization` and
`Access-Control-Allow-Credentials: false`. `OPTIONS` requests are answered with
`204` (`cmd/gateway/main.go`, `gateway/middleware/cors.go`).

## Authentication

Bearer tokens are HMAC-signed JWTs (`gateway/middleware/auth.go`):

- Only HMAC signing methods are accepted, verified with `auth.hmacSecret`.
- `auth.issuer` and `auth.audience`, when set, must match the token's `iss` and
  `aud` claims. With `auth.audience` set, a token that has no `aud` claim is
  rejected.
- A token must carry an `exp` claim; one without it, or one that has expired, is
  rejected.
- Scopes are read from the claim named by `auth.scopeClaim` (default `scope`),
  either as a space-separated string or as an array.
- Clock-skew leeway is `auth.clockSkew` (default 2 minutes, capped at 2 minutes).
- Responses: `401 missing bearer token`, `401 invalid token`,
  `403 insufficient scope`.

Rate limiting runs before authentication on each route.

### Secure defaults

`auth.enabled` defaults to `true` and `auth.allowAnonymous` defaults to `false`
(`gateway/config/config.go`). Anonymous access requires
`auth.allowAnonymous: true` **and** at least one entry in `auth.optionalPaths`
(the loader rejects the config otherwise). Each optional path must start with
`/` and is matched as a string prefix against the request path. Anonymous access
only affects routes that require a token in the table above.

```yaml
auth:
  hmacSecret: "<shared HMAC secret>"
  allowAnonymous: true
  optionalPaths:
    - /v1/lending/markets
    - /v1/lending/markets/get
```

The gateway does not expand environment variables inside the YAML file; put the
literal secret in the file (for example through a templated ConfigMap, as the
Helm chart does with `secrets.gatewayHMAC`).

The loader returns `auth.enabled must be explicitly set for sensitive
deployments` when `auth.enabled` is omitted and any of `security.autoUpgradeHTTP`,
`security.tlsCertFile`, `security.tlsKeyFile` or `security.tlsClientCAFile` is
set. Set `auth.enabled: true` or `false` explicitly in those deployments.

`deploy/compose/config/gateway.yaml` sets `auth.enabled: false` for local use;
do not carry that into shared environments.

## Configuration

The gateway takes `--config <path>` to a YAML file (`gateway/config/config.go`).
Defaults apply for every omitted key:

| Key | Default |
| --- | ------- |
| `listen` | `:8080` |
| `readTimeout`, `writeTimeout` | `30s` |
| `idleTimeout` | `120s` |
| `observability.serviceName` | `nhb-gateway` |
| `observability.metrics`, `.tracing`, `.logRequests` | `true` |
| `observability.metricsPrefix` | `gateway` |
| `auth.enabled` | `true` |
| `auth.scopeClaim` | `scope` |
| `auth.allowAnonymous` | `false` |
| `auth.clockSkew` | `2m` |
| `security.allowInsecure` | `false` |
| `ipv4RateLimitPrefix` | `24` |

Other keys: `services[]` (`name`, `endpoint`, `timeout`, `insecureSkipVerify`),
`rateLimits[]` (`id`, `requestsPerMinute` or `ratePerSecond`, `burst`, `paths`),
`trustedProxies` (see [Rate limits](#rate-limits)), `auth.hmacSecret`,
`auth.issuer`, `auth.audience`, `auth.optionalPaths`,
`security.autoUpgradeHTTP`, `security.tlsCertFile`, `security.tlsKeyFile`,
`security.tlsClientCAFile`. A relative TLS path is resolved against the config
file's directory. `cmd/gateway` reads only `name` and `endpoint` from each
`services[]` entry and only `id`, `requestsPerMinute`/`ratePerSecond` and `burst`
from each `rateLimits[]` entry; `timeout`, `insecureSkipVerify` and `paths` are
parsed but not used. Backend HTTP clients use fixed timeouts (10 s for the
transaction route, 15 s for the compatibility dispatcher).

Flags and environment variables:

| Name | Effect |
| ---- | ------ |
| `--compat-mode` (`enabled`, `disabled`, `auto`) | Overrides `NHB_COMPAT_MODE` |
| `NHB_COMPAT_MODE` | Same values; default `auto` |
| `--allow-insecure` | Dev only, see Transport security |
| `NHB_ENV` | Environment name; `dev` relaxes the HTTPS rules |
| `NHB_GATEWAY_LENDING_URL`, `NHB_GATEWAY_SWAP_URL`, `NHB_GATEWAY_GOV_URL`, `NHB_GATEWAY_CONSENSUS_URL` | Backend endpoint overrides |
| `NHB_GATEWAY_AUTO_HTTPS` | Boolean; overrides `security.autoUpgradeHTTP`. Has no effect on `http://` endpoints, see Transport security |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_INSECURE` | OpenTelemetry export (see [Observability](../ops/observability.md)) |

### Backend endpoints

Built-in defaults, overridden first by the `NHB_GATEWAY_*_URL` variables and then
by matching `services[]` entries in the YAML file:

| Service | Default endpoint |
| ------- | ---------------- |
| `lendingd` | `http://127.0.0.1:7101` |
| `swapd` | `http://127.0.0.1:7102` |
| `governd` | `http://127.0.0.1:7103` |
| `consensusd` | `http://127.0.0.1:7104` |

### Rate limits

Limits are token buckets keyed by rate-limit key and client identity. The limiter
runs before authentication, so the identity is never taken from a header the caller
chooses: it is the address the connection came from (an IPv6 address counts as its
`/64`, and an IPv4 address as its network of `ipv4RateLimitPrefix` bits, a `/24` unless
the key says otherwise: whoever rents a `/24` can send from any of its 256 addresses,
so each address on its own would give that actor 256 times the allowance). Clients that
really share a `/24` (an office, a carrier's address pool) share one bucket; if honest
users are throttled for that reason, set a longer prefix, up to `32` for the exact
address. The setting takes 16 to 32 (0 or no key is the default) and the gateway
refuses a value outside that range. `X-API-Key` plays no part. When that peer is listed in `trustedProxies` (IP
addresses or CIDR ranges), the client address the proxy relayed is used instead: the
rightmost `X-Forwarded-For` entry that is not itself a listed proxy, or `X-Real-IP`
when there is no `X-Forwarded-For`. A header that does not hold a usable address is
ignored. `trustedProxies` is empty by default, which ignores every forwarded header,
so clients behind a proxy share one bucket per proxy address until the proxy is
listed; the gateway logs that at start-up and refuses an entry that covers every
address. What a rollout behind an ingress or load balancer needs is listed in
[Gateway rate limits behind a proxy](../ops/security.md#gateway-rate-limits-behind-a-proxy). At most 100000 buckets are held (the least recently used is dropped first)
and a bucket with no requests for 5 minutes is dropped. Exceeding a bucket returns
`429`. `requestsPerMinute` is converted to a per-second rate; `ratePerSecond` takes
precedence when both are set. If `rateLimits` is empty, the gateway uses these built-in limits:
`lending` 2/s burst 20, `swap` 1/s burst 10, `gov` 1/s burst 10, `consensus`
4/s burst 40. Whether or not `rateLimits` is empty, the `compat` key (used by
`/rpc`) gets 2/s burst 20 when no entry with the id `compat` exists
(`cmd/gateway/main.go`). A route whose key has no entry is not limited.

### Transport security

The gateway checks these rules at startup (`cmd/gateway/main.go`):

- Unless `NHB_ENV=dev`, every backend endpoint (including the built-in defaults
  above) must use `https://`, otherwise it exits with
  `<service> endpoint must use https:// when NHB_ENV=<env>`. This check runs
  before the auto-upgrade step, so `security.autoUpgradeHTTP: true` and
  `NHB_GATEWAY_AUTO_HTTPS=true` cannot migrate an `http://` endpoint: outside
  `dev` the process has already exited, and in `dev` `EnforceSecureScheme`
  returns `http://` endpoints unchanged (`gateway/config/config.go`). Configure
  `https://` endpoints directly. In `dev`, plaintext is allowed.
- The gateway itself needs `security.tlsCertFile` and `security.tlsKeyFile` (TLS
  1.2 minimum). Setting `security.tlsClientCAFile` requires and verifies client
  certificates. Without a certificate and key it exits unless
  `security.allowInsecure: true` or `--allow-insecure` is set.
- `security.allowInsecure` and `--allow-insecure` require `NHB_ENV=dev` and a
  loopback `listen` address (`127.0.0.1`, `::1` or `localhost`).

## Compatibility mode

`/rpc` accepts JSON-RPC (single or batch, body limit 1 MiB, at most 10 calls in a
batch, otherwise `-32600`) and translates selected method names to backend REST
calls through the table in `gateway/compat/mapping.go` (for example
`lending_getMarket`, `swap_limits`, `gov_getProposal`, `consensus_status`).
Unknown methods return `-32601`.

- `--compat-mode` / `NHB_COMPAT_MODE` accept `enabled`, `disabled` or `auto`.
  `auto` follows the active phase in `deprecations.yaml`; `phase-a` enables it.
- Responses carry `Warning`, `Link` and `X-NHB-Compat-Phase` headers.
- `/rpc` sits behind the rate limiter (key `compat`) and the same authenticator
  as the other routes (`gateway/routes/router.go`): with `auth.enabled: true` a
  request needs a valid bearer token unless its path is one of `auth.optionalPaths`
  with `auth.allowAnonymous: true`. The route itself requires no scope, but the
  dispatcher holds each call to the scopes of the service that would answer it:
  `lending` for `lendingd`, `swap` for `swapd`, `gov` for `governd`, none for
  `consensusd`. A caller whose token lacks the scope gets the JSON-RPC error
  `-32004 insufficient scope`. A request that came in without a token
  (authentication off, or an open path) is not held to scopes
  (`gateway/compat/compat.go`, `ScopeGuard`).
- The caller's `Authorization` header is forwarded to the backend with each call;
  no other caller header is.

## Observability

- `GET /metrics` exposes `<metricsPrefix>_requests_total{route,method,status}`
  and `<metricsPrefix>_request_duration_seconds{route,method}`
  (`gateway/middleware/observability.go`). The request counters are recorded
  only when `observability.metrics` or `observability.tracing` is true.
- With `auth.enabled` true, `/metrics` takes the same bearer authentication as the
  service routes and needs the scope `metrics:read` (`routes.MetricsScope`), so a
  scraper is given its own token with that scope and no other. A Prometheus job
  sends it with `authorization: { credentials_file: ... }`. With authentication
  off the endpoint is open, as every other route is; keep the listener on a
  private network in that case.
- The gateway wraps its handler in `otelhttp` only when `observability.tracing`
  is true, and injects trace context into proxied requests.
- Request logging is controlled by `observability.logRequests`.
