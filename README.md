# safeproxy

A small Go proxy that keeps upstream credentials away from the agent.

The agent runs in a container (or as a separate process) and is given one
thing: an OpenAI-compatible base URL such as `http://safeproxy:8787/v1` and a
throwaway API key. The real OpenCode Go account token and the DeepSeek API key
live only in the proxy's environment or read-only credential mounts. If the
agent leaks its own configuration, it leaks a URL and a placeholder, not a
billable credential.

```
┌──────────────────┐        HTTP         ┌──────────────────┐       HTTPS       ┌──────────────────────┐
│  agent container │ ──────────────────> │     safeproxy    │ ────────────────> │ opencode.ai          │
│  no credentials  │  /v1/chat/…         │  holds credentials│                  │ api.deepseek.com     │
│  no egress       │  /v1/responses      │  injects Bearer   │                  │                      │
└──────────────────┘                     └──────────────────┘                   └──────────────────────┘
```

The proxy is a credential injector and a narrow allowlist, not a general
forward proxy: the client can choose a configured upstream and a model, but
cannot choose a URL.

## Supported providers and endpoints

| Provider | Base URL used upstream | Credential |
|---|---|---|
| `opencode` (OpenCode Go subscription) | `https://opencode.ai/inference/go/openai/v1` | OpenCode CLI account access token (`st_…`), read live from the CLI store or supplied statically |
| `deepseek` (DeepSeek API) | `https://api.deepseek.com` | `DEEPSEEK_API_KEY` (`sk-…`) |

Endpoints exposed by the proxy:

| Method | Path | Behaviour |
|---|---|---|
| `POST` | `/v1/chat/completions` | forwarded to Chat Completions |
| `POST` | `/v1/responses` | forwarded to the Responses API |
| `POST` | `/v1/completions` | forwarded as-is (legacy; provider-dependent) |
| `GET` | `/v1/models` | merged model list from the selected upstreams, enriched with models.dev metadata when available; a duplicate id is attributed to the upstream the bare model routes to |
| `GET` | `/healthz`, `/readyz` | liveness/readiness |

Path-prefixed variants force an upstream without touching the model name:

```
/opencode/v1/chat/completions
/opencode/v1/responses
/deepseek/v1/chat/completions
/deepseek/v1/responses
/deepseek/v1/models
```

Or namespace the model itself (`deepseek/deepseek-flash`); the prefix is
stripped before the request reaches that upstream.

## Quick start (host binary)

```sh
go build -o safeproxy ./cmd/safeproxy
export DEEPSEEK_API_KEY=sk-...
./safeproxy --config config.example.yaml
```

`config.example.yaml` is a complete, commented reference. With no config file
at all the defaults are:

* listen on `127.0.0.1:8787`;
* OpenCode Go with a live account token from the CLI store;
* DeepSeek with `DEEPSEEK_API_KEY`;
* unknown models go to OpenCode Go;
* `deepseek-chat`, `deepseek-reasoner`, `deepseek-flash`, and
  `deepseek-v4-pro` go to the DeepSeek API;
* upstream requests follow `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` when set;
* `/v1/models` entries are enriched from `https://models.dev/api.json`.

Validate without starting:

```sh
./safeproxy --config config.example.yaml --check
```

Try it:

```sh
curl -s http://127.0.0.1:8787/v1/models

curl -s http://127.0.0.1:8787/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}'

curl -s http://127.0.0.1:8787/v1/responses \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-flash","input":"hi"}'
```

The `Authorization` header sent to the proxy is ignored and replaced. When
`listen.token` is configured, the client must send that token instead; it is
never forwarded upstream.

## OpenCode Go credentials

OpenCode Go inference does **not** accept the `opencode-go` API key from
`auth.json`. The CLI posts to `/inference/go/openai/v1/...` with the account
access token from its `opencode` OAuth credential. The proxy therefore reads
that token, not the API key.

The default `auth.source: auto` for `opencode` resolves in this order:

1. `auth.token` (literal);
2. `auth.file` (re-read when the file changes);
3. a non-empty `auth.env` (default `OPENCODE_GO_OAUTH_TOKEN`);
4. the live OpenCode CLI store.

The live store is read read-only from:

* `$OPENCODE_DB` when set;
* otherwise `$XDG_DATA_HOME/opencode/opencode.db` or
  `~/.local/share/opencode/opencode.db`;
* with a legacy `auth.json` fallback in the same directory.

The SQLite database is opened with `mode=ro` and `query_only`, so the proxy
never writes to the CLI's state. The credential is cached for `auth.ttl`
(default `60s`); a `401` invalidates the cache, re-reads the store, and retries
the request once with the new token. That follows the CLI's own refresh
without storing a copy that goes stale.

The live store also supplies `metadata.orgID`, sent as
`x-opencode-org-id`; `org_id` is a static fallback.

The store keeps one row per account the CLI has ever signed in to, and signing
in to another account leaves the previous row behind with an expired token. The
proxy follows the CLI's choice: the row flagged `active` wins, then the newest
`time_updated`, then insertion order. On a store written before the `active`
flag existed it falls back to the legacy ordering. That keeps the proxy on the
account the CLI is actually using after a subscription or account change.

The inference endpoint has no `/models` route, so the default
`models_url` for OpenCode is the public Go catalogue at
`https://opencode.ai/zen/go/v1/models`. It is fetched with the same account
token. The models endpoint is not required for inference: a listing failure is
logged and the remaining upstreams are still returned by `/v1/models`.

A directory containing `opencode.db`, `opencode.db-wal`, and
`opencode.db-shm` was tested with mode `0555`; SQLite's read-only WAL support
reads it without writing. If your SQLite build or mount still cannot open the
WAL index, the proxy logs the error and falls back to `auth.json`; if that also
fails, either mount the OpenCode data directory read-write (the proxy still
opens the DB `mode=ro`) or configure a static token.

### Per-conversation session header

The OpenCode gateway requires a stable `x-opencode-session` per conversation
and uses it for routing affinity and prompt-cache locality. The proxy resolves
it in this order:

1. an inbound `x-opencode-session`, `x-safeproxy-session`, or `x-session-id`;
2. `prompt_cache_key`;
3. a stable hash of the conversation opening (`session.fallback: derived`);
4. a random id, or nothing (`fallback: random` / `skip`).

Values are accepted only if they are non-empty visible ASCII and at most
`session.max_length` characters. The value is an affinity key, never a
credential. If the DSH OpenCode Go plugin is installed, it stamps its own
conversation id and the proxy passes it through unchanged.

## DeepSeek credentials

The default is `DEEPSEEK_API_KEY`. Other options:

```yaml
upstreams:
  deepseek:
    auth:
      source: file
      file: /run/secrets/deepseek_key
```

```yaml
upstreams:
  deepseek:
    auth:
      source: dsh_credentials
      name: DEEPSEEK_API_KEY
      path: /home/you/.dsh/.credentials.yaml
```

`dsh_credentials` reads `refs.<name>` from the DSH credential YAML file and
follows file changes. It is convenient on this host, where the key already
lives in `~/.dsh/.credentials.yaml`; inside Docker, mount that file read-only.

DeepSeek's Responses API is stateless: clients must send the full context in
`input` and cannot use `previous_response_id`. That is an upstream property,
not something the proxy adds.

## Model metadata

OpenCode's public Go catalogue returns only `id`, `object`, `created`, and
`owned_by`, so agents cannot see a model's context window, output limit,
capabilities, or price. safeproxy fetches `https://models.dev/api.json` at
startup, keeps it in memory, and refreshes it every 12 hours by default.

Each upstream can name a models.dev provider:

```yaml
upstreams:
  opencode:
    catalog_provider: opencode-go   # default
  deepseek:
    catalog_provider: deepseek      # default
```

For every `/v1/models` entry with a matching id, the models.dev model object
fills fields the upstream did not send: `name`, `description`, `family`,
`reasoning`, `tool_call`, `structured_output`, `temperature`, `knowledge`,
`release_date`, `last_updated`, `open_weights`, `status`, `cost`, `limit`, and
the rest of the catalogue entry. The flat aliases used by DeepSeek's own
catalogue are added as well:

```json
{
  "id": "glm-5.2",
  "object": "model",
  "created": 1793017591,
  "owned_by": "opencode",
  "name": "GLM-5.2",
  "description": "Open flagship GLM for long-horizon coding agents",
  "family": "glm",
  "context_window": 1000000,
  "max_output_tokens": 131072,
  "input_modalities": ["text"],
  "output_modalities": ["text"],
  "limit": {"context": 1000000, "output": 131072},
  "cost": {"input": 1.4, "output": 4.4, "cache_read": 0.26}
}
```

Upstream values always win: the catalogue only fills gaps, and `id`,
`object`, `created`, and `owned_by` are never replaced. models.dev's
`provider` block is dropped because it duplicates the configured base URL.
Models missing from models.dev, or with a different id, are returned
unchanged.

`X-Safeproxy-Catalog` names the catalogue providers that matched and
`X-Safeproxy-Catalog-Matches` counts the enriched entries. `GET /` reports the
catalogue's load state, provider count, model count, and last error. The fetch
is optional: if models.dev is unreachable, startup continues, inference and
unenriched listings keep working, and the next refresh retries. Set
`catalog_provider: ""` for one upstream or `catalog.enabled: false` globally to
disable it.

## Routing

```yaml
routing:
  default_upstream: opencode
  models:
    deepseek-chat: deepseek
    deepseek-reasoner: deepseek
    deepseek-flash: deepseek
    deepseek-v4-pro: deepseek
  prefixes:
    opencode: opencode
    deepseek: deepseek
  allow_models: []
  deny_models: []
```

* `default_upstream` serves every model not matched by an exact entry or a
  prefix.
* `models` is an exact `model id -> upstream` map.
* `prefixes` maps `prefix/model` to an upstream and strips `prefix/`. An
  unknown prefix such as `deepseek-ai/DeepSeek-V4-Pro-0813` is left intact, so
  vendor model ids with a slash keep working.
* Path prefixes (`/opencode/...`, `/deepseek/...`) win over model routing.
* `allow_models` is an allowlist of `path.Match` patterns; `deny_models`
  always wins. When set, `/v1/models` is filtered too.
* Models that fail routing return `403 model_not_allowed`, not an upstream
  call.

Examples:

```sh
# Force DeepSeek and strip the namespace.
curl ... /v1/chat/completions -d '{"model":"deepseek/deepseek-flash", ...}'

# Force OpenCode Go regardless of the model map.
curl ... /opencode/v1/chat/completions -d '{"model":"deepseek-flash", ...}'
```

## Docker Compose

The compose file runs the proxy with a read-only root filesystem, no
capabilities, a non-root UID, and **no published port**. The proxy joins two
networks:

* `default` — egress to the providers;
* `safeproxy_agents` (`internal: true`) — the only network the agent joins.

### Upstream proxy / unreliable direct routes

`HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` from the proxy process are used
for upstream connections by default (`server.use_env_proxy: true`). This is
the practical escape hatch when direct access to `opencode.ai` or
`api.deepseek.com` is unreliable or filtered. For HTTPS upstreams the bearer
travels inside TLS, so the egress proxy sees the destination host but not the
token. If you prefer explicit configuration, set `server.proxy_url` to
`http://host:port`, `https://host:port`, `socks5://host:port`, or
`socks5h://host:port`; it takes precedence over the environment.

`NO_PROXY` follows Go's syntax: comma-separated hostnames, domain suffixes,
IP addresses/CIDR blocks, or a single `*`. Shell-style wildcards such as
`192.168.*` are not expanded; use `192.168.0.0/16` instead. The local
healthcheck always connects directly and ignores the proxy variables.

The compose file does **not** blindly inherit the host `HTTP_PROXY` /
`HTTPS_PROXY`: those often point at `127.0.0.1`, which inside the container is
the container itself. Set the explicitly named `SAFEPROXY_HTTP_PROXY`,
`SAFEPROXY_HTTPS_PROXY`, and `SAFEPROXY_NO_PROXY` variables instead; they are
forwarded to the safeproxy container as `HTTP_PROXY`, `HTTPS_PROXY`, and
`NO_PROXY`. If the proxy listens on the Docker host, uncomment the
`extra_hosts` block in `docker-compose.yml` and use
`http://host.docker.internal:3128`. To force direct connections, set
`server.use_env_proxy: false` in `config.docker.yaml` or use
`server.proxy_url` for one explicit proxy.

```sh
cp .env.example .env
$EDITOR .env                                # DEEPSEEK_API_KEY=...
export OPENCODE_DATA_DIR="$HOME/.local/share/opencode"
export SAFEPROXY_UID="$(id -u)" SAFEPROXY_GID="$(id -g)"

docker compose up -d --build
docker compose ps
docker compose logs -f safeproxy
```

The OpenCode CLI data directory is mounted at `/opencode:ro` and
`config.docker.yaml` points the store there. If you prefer the DSH credential
file over an environment variable, mount it and switch the DeepSeek auth block
as described in `config.docker.yaml`.

Attach an agent to the network:

```yaml
services:
  agent:
    image: your-agent
    environment:
      OPENAI_BASE_URL: http://safeproxy:8787/v1
      OPENAI_API_KEY: unused
    networks:
      - agents

networks:
  agents:
    external: true
    name: safeproxy_agents
```

`examples/agent-compose.yaml` is a runnable example.

Verify the agent cannot reach the providers and can reach the proxy:

```sh
docker compose -f examples/agent-compose.yaml run --rm agent \
  sh -c 'wget -qO- http://safeproxy:8787/healthz; echo; wget -qO- --timeout=3 https://api.deepseek.com || echo "no direct egress"'
```

### Host-run proxy, containerized agent

Run the binary on the host (systemd or a shell) with a bind address reachable
from Docker, for example `0.0.0.0:8787` on a private bridge. Then give the
agent:

```yaml
extra_hosts:
  - "host.docker.internal:host-gateway"
environment:
  OPENAI_BASE_URL: http://host.docker.internal:8787/v1
```

Keep the listener behind the host firewall; do not expose it on a public
interface.

## Client configuration

OpenAI Python:

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://safeproxy:8787/v1",
    api_key="unused",  # or SAFEPROXY_CLIENT_TOKEN when enabled
)

print(client.chat.completions.create(
    model="deepseek-v4.1-flash",
    messages=[{"role": "user", "content": "hi"}],
).choices[0].message.content)

print(client.responses.create(model="deepseek-flash", input="hi").output_text)
```

DSH route (the proxy can sit in front of the existing OpenCode Go route; the
plugin's `x-opencode-session` header passes through):

```yaml
- id: llm-pi-ai
  name: '@deepseek-ai/dsh-llm-pi-ai'
  config:
    providers:
      safeproxy:
        displayName: safeproxy
        apiKey: unused
        api: openai-completions
        baseURL: http://safeproxy:8787/v1
        models:
          - id: deepseek-v4.1-flash
          - id: glm-5.3
      safeproxy-responses:
        displayName: safeproxy (responses)
        apiKey: unused
        api: openai-responses
        baseURL: http://safeproxy:8787/v1
        models:
          - id: deepseek-v4.1-flash
```

Codex / any Responses client: set `base_url` (or `OPENAI_BASE_URL`) to
`http://safeproxy:8787/v1` and any non-empty API key.

## Configuration reference

### `listen`

| Field | Default | Meaning |
|---|---|---|
| `addr` | `127.0.0.1:8787` | listen address |
| `token` | empty | required client bearer token, if set |
| `token_env` | empty | environment variable that supplies `token`; empty means auth off |
| `tls_cert`, `tls_key` | empty | serve HTTPS directly; set both or neither |

### `server`

| Field | Default | Meaning |
|---|---|---|
| `read_header_timeout` | `15s` | request-header deadline |
| `idle_timeout` | `120s` | keep-alive idle timeout |
| `shutdown_timeout` | `10s` | graceful shutdown budget |
| `max_request_bytes` | `256 MiB` | hard request body cap; bodies over 4 MiB spill to a temp file, bodies over the cap get `413` |
| `response_header_timeout` | `120s` | timeout waiting for upstream headers |
| `dial_timeout` | `10s` | TCP dial timeout |
| `tls_handshake_timeout` | `10s` | upstream TLS handshake timeout |
| `idle_conn_timeout` | `90s` | upstream idle connection timeout |
| `max_idle_conns` | `100` | upstream idle connection pool |
| `max_idle_conns_per_host` | `16` | per-host idle pool |
| `models_cache_ttl` | `5m` | `/v1/models` cache; `0` disables |
| `access_log` | `true` | one structured line per request (no bodies, no secrets) |
| `use_env_proxy` | `true` | route upstream requests through `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` |
| `proxy_url` | empty | explicit proxy (`http`, `https`, `socks5`, `socks5h`), taking precedence over the environment |

### `catalog`

| Field | Default | Meaning |
|---|---|---|
| `enabled` | `true` | fetch models.dev metadata and enrich `/v1/models` |
| `url` | `https://models.dev/api.json` | catalogue document; point it at a mirror if needed |
| `timeout` | `15s` | startup fetch and refresh timeout |
| `refresh_interval` | `12h` | catalogue refresh period; `0` keeps the startup snapshot |

The catalogue fetch uses the same egress proxy as inference, sends no
credentials, and a failure is logged without stopping the proxy.

### `upstreams.<name>`

| Field | Default | Meaning |
|---|---|---|
| `base_url` | provider default | upstream root; the proxy appends `/chat/completions`, `/responses`, `/models` |
| `models_url` | OpenCode catalogue / `base_url + /models` | full URL for `GET /v1/models` |
| `catalog_provider` | `opencode-go` / `deepseek` | models.dev provider id used to enrich `/v1/models`; empty disables enrichment for this upstream |
| `disabled` | `false` | omit this upstream |
| `auth.source` | `auto` | `auto`, `static`, `env`, `file`, `dsh_credentials`, `opencode_store` |
| `auth.token` / `auth.file` / `auth.env` | — | static credential, rotating file, or environment variable |
| `auth.name` / `auth.path` | — | DSH `refs.<name>` and credential file for `dsh_credentials` |
| `auth.db` / `auth.auth_json` | discovery | explicit OpenCode store paths |
| `auth.ttl` | `60s` for OpenCode | live credential cache |
| `headers` | — | extra upstream headers; proxy-managed headers are rejected |
| `org_id` | empty | static `x-opencode-org-id` fallback |
| `session.*` | OpenCode: on; DeepSeek: off | affinity header policy |

### `routing`

| Field | Default | Meaning |
|---|---|---|
| `default_upstream` | `opencode` | fallback for unmatched models |
| `models` | DeepSeek ids | exact model -> upstream |
| `prefixes` | `opencode`, `deepseek` | namespace prefix -> upstream |
| `allow_models` | empty | allowlist patterns (`path.Match`) |
| `deny_models` | empty | denylist patterns; wins over allow |

### `log`

| Field | Default | Meaning |
|---|---|---|
| `level` | `info` | `debug`, `info`, `warn`, `error` |
| `format` | `text` | `text` or `json` |

## Security model

What this protects:

* an agent that reads its own filesystem, environment, or conversation
  history cannot recover the real OpenCode or DeepSeek credential;
* an agent cannot ask the proxy to fetch an arbitrary URL: only configured
  upstreams and the four endpoint shapes are reachable;
* client `Authorization`, `Cookie`, `X-Api-Key`/`Api-Key`,
  `OpenAI-Organization`, `X-Opencode-Client`, `X-Opencode-Org-Id`,
  `X-Opencode-Session`, `n-session`, `X-Request-Id`, and forwarding headers are
  stripped before the upstream request; the proxy sets its own;
* upstream requests follow `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` by
  default (set `use_env_proxy: false` to force direct connections). For an
  HTTPS upstream the bearer stays inside TLS, so the egress proxy sees the
  hostname but not the token; for a plain-HTTP upstream it can see the bearer,
  which is another reason to keep `base_url` on HTTPS;
* a proxy URL may carry `Proxy-Authorization` credentials; those are never
  logged and URL userinfo is redacted from transport error messages;
* request and response bodies are never logged; access logs contain the path,
  model, upstream, status, timing, and request id only.

What it does not protect:

* an agent can still spend credits through the proxy if it can reach it. The
  default configuration deliberately has no client auth (network isolation is
  the boundary). Set `listen.token`, keep the service on a private Docker
  network, and use `routing.allow_models` to reduce blast radius;
* the proxy sees prompts and responses. It is part of the trusted computing
  base;
* a compromised host or proxy process reveals everything; run it with a
  read-only root filesystem, a non-root user, no capabilities, and a minimal
  image;
* there is no per-client rate limiter. Put one in front if several untrusted
  agents share the proxy.

Recommended hardening checklist:

- [ ] no published ports; agent-only `internal: true` network;
- [ ] `listen.token` when more than one container can reach the proxy;
- [ ] `routing.allow_models` with the models the agent actually needs;
- [ ] read-only credential mounts;
- [ ] read-only root filesystem + `tmpfs /tmp` (the compose file does this);
- [ ] log shipping without request bodies;
- [ ] rotate credentials if the agent container or proxy host is compromised.

## Limitations

* Only OpenAI-compatible Chat Completions and Responses are proxied. Anthropic
  Messages, embeddings, files, and websockets are not exposed.
* The proxy does not translate between API shapes; `responses` goes to a
  provider that serves Responses, `chat/completions` to one that serves Chat
  Completions.
* The only request mutation is stripping a routing prefix from the top-level
  `model` field. Everything else is forwarded byte-for-byte.
* The only response mutation is enrichment of `/v1/models` entries from
  models.dev; inference responses and SSE streams are never modified.
* models.dev is a third-party catalogue. Its ids must match the upstream id
  exactly, and its limits, prices, and capabilities can lag behind the
  provider. The proxy never overrides values the upstream already reports.
* The only automatic retry is one retry after a `401` with a refreshed
  credential. `429` and `5xx` are returned to the client unchanged; retrying a
  billable generation is the client's decision.
* SSE is streamed through with a flush per chunk. There is no response
  buffering, caching, or compaction.
* DeepSeek's Responses API is stateless; `previous_response_id` and
  `conversation` are not supported upstream.
* One proxy process, one configuration. There is no hot reload; SIGHUP is not
  handled; restart to apply changes.

## Development

```sh
make test        # go test ./...
make race        # go test -race ./...
make vet
make build
make check       # validate config.example.yaml and print the resolved routes
```

Layout:

```
cmd/safeproxy        flags, listener, graceful shutdown, healthcheck
internal/config      YAML schema, defaults, validation
internal/catalog     models.dev fetch, refresh, lookup
internal/credentials env/file/DSH/live-OpenCode providers
internal/routing     model -> upstream policy
internal/session     x-opencode-session affinity policy
internal/payload     request probe and model rewrite
internal/proxy       HTTP handler, streaming, spool, models cache
```

Tests cover the credential providers (including a real temporary SQLite
store), routing and session policy, request spooling, catalogue loading and
refresh, and end-to-end proxy behaviour with fake upstreams: credential
injection, header stripping, 401 refresh, model rewriting, metadata
enrichment, SSE streaming, model filtering, and body limits.

## License

MIT. See [LICENSE](LICENSE).
