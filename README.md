# DeepSeek v4.1 Flash Reverse Proxy

Use every DeepSeek v4.1 Flash reasoning mode — **without changing your OpenAI clients**.

DeepSeek v4.1 Flash reasons by default and its chat template takes a numeric reasoning effort that decides how much thinking it does. Activating a given effort normally requires sending vendor-specific parameters such as `chat_template_kwargs`, which most OpenAI clients do not expose.

**deepseek-41f-rp** is a lightweight HTTP reverse proxy designed to sit **in front of an OpenAI-compatible backend serving DeepSeek v4.1 Flash** (a vLLM gateway or Basalt). It exposes each reasoning mode as a distinct virtual model name. Your client simply picks the model — the proxy writes the single reasoning effort member the backend honours, strips the effort and thinking members the client sent, and reports the virtual model name back.

## Scope

The proxy covers the Chat Completions, Responses, Completions, Tokenize and Models APIs.

## Architecture & Design Philosophy

This proxy is an **adaptation layer**. It sits directly in front of an inference server to inject the DeepSeek-specific reasoning parameters, but otherwise preserves native backend behaviour. It does not terminate TLS, authenticate clients, or rate limit, but it passes all headers—including `Authorization`—through to the backend untouched, except `Host`, which is set to the `-target` host so the backend routes the request. It shares the backend's exposure boundary: do not expose this proxy to any network you would not expose the backend itself to.

- **No artificial timeouts:** LLM inference duration is inherently unpredictable. The proxy does not impose global request or response timeouts. Client disconnects cancel the request context, which propagates upstream immediately.
- **Full body materialization:** Request bodies are read entirely into memory to allow JSON rewriting (100 MiB of body are accepted on `POST /v1/chat/completions`, `POST /v1/responses`, `POST /v1/completions` and `POST /tokenize`, and a larger body is refused with HTTP 413). Non-streaming responses are also read in full to rewrite the model name and the reasoning fields. Streaming responses are processed incrementally (event by event, 10 MiB per event) and are not held in memory.
- **Single-target only:** The proxy forwards to one backend. It is not a load balancer.
- **Backend-agnostic:** The same mechanism works on vLLM and on Basalt: the reasonings the backends report in their payloads (`reasoning`/`reasoning_content`, the `models` key, `response.model`) drive the rewrites, so no backend flag is needed. Request paths are forwarded as they are—percent-encoding and a trailing slash included—except on the five fixed routes (`POST /v1/chat/completions`, `POST /v1/responses`, `POST /v1/completions`, `POST /tokenize` and `GET /v1/models`), which always ask the backend for their own literal path whatever percent-encoding the client spelled the request with; `-target` is only the origin, plus the base path of its URL when it has one; that base path is prefixed to every forwarded path in its escaped form (percent-encoding included), joined with a single slash, with a trailing slash on the base path dropped and with the unescaped `.` and `..` segments and repeated slashes in it cleaned — an escaped segment such as `%2E%2E` is kept as written, never decoded.

## Core Functionality

This proxy's primary purpose is to:

1. **Expose DeepSeek v4.1 Flash's reasoning modes as virtual model names**, so no client-side change is required:
   - **`<prefix>`** — the base model: the reasoning effort follows the client's `reasoning_effort` (or the request's `reasoning.effort`), with the midpoint effort applied when the client sends none.
   - **With `-enable-extended-models`**, six fixed-level models and the non-reasoning model are added:
     - `<prefix>-instruct` — reasoning off, whatever the client asks for
     - `<prefix>-thinking-minimal`, `<prefix>-thinking-low`, `<prefix>-thinking-medium`, `<prefix>-thinking-high`, `<prefix>-thinking-xhigh`, `<prefix>-thinking-max` — one fixed reasoning effort each
   - The prefix (`deepseek41f`) is customizable via `-virtual-model-prefix` to differentiate deployments.
2. **Send one reasoning effort member in the numeric form the backends accept.** The ladder levels are sent as numbers, because each backend resolves the named labels differently on its own:

   | Level | Value sent |
   |-------|-----------|
   | `minimal` | `18` |
   | `low` | `27` |
   | `medium` | `50` (also the default when the client sends no effort) |
   | `high` | `61` |
   | `xhigh` | `84` |
   | `max` | `100` |

   A client may also send a canonical integer between 1 and 100 as a string (`"7"`, `"100"`), which is passed as that integer. Anything else — an unknown string, `0`, `101`, `018`, a JSON number, a boolean, `null`, an array or an object — is refused with HTTP 400 and never reaches the backend.
3. **Remove every client effort and thinking member before writing its own.** Both spellings are removed at the top level (`reasoning_effort`, `enable_thinking`, `thinking`) and inside `chat_template_kwargs`, so the two backends can never disagree about which field wins. Every other `chat_template_kwargs` member the client sent is kept.
   - On `/v1/chat/completions` the value goes to `chat_template_kwargs.reasoning_effort`: a JSON number for a level, and the off value as a JSON string for reasoning off.
   - On `/v1/responses` the value goes to `reasoning.effort`, as a JSON string in every case. Other members of the client's `reasoning` object are preserved; an absent or `null` `reasoning` member is treated as an empty object, and a `reasoning` member that is not an object is refused with HTTP 400.
4. **Reasoning off** is asked for by the client with either of the two spellings `none` and `chat`, by selecting `<prefix>-instruct`, or by a `null`-free `reasoning.effort` of `none`/`chat`. The proxy writes **one** value to the backend: `none` by default, or `chat` — the chat template's own value — when `-chat-reasoning-effort` is set.
5. **Apply the recommended sampling values** for every virtual model on `/v1/chat/completions` and `/v1/responses`: `temperature` 1.0 and `top_p` 1.0. By default only the members the client omitted are filled; with `-enforce-sampling-params` both are always set. No other sampling member is added or changed.
6. **Mirror the two reasoning fields** so that a client finds them whichever one it reads:
   - **Responses:** when the backend reported a non-empty `reasoning_content` or `reasoning`, both members carry that same string (`reasoning_content` wins if both are non-empty). When there is no reasoning at all, neither member is present, so clients do not render an empty thinking block.
   - **Request messages:** a message carrying a non-empty `reasoning_content` and no `reasoning` gets `reasoning` with the same string, and the other way round. A message with both, with neither, or with an empty or non-string value is left alone.
7. **Rewrite the model name** to the actual backend model name before forwarding, and back to the virtual model name in the response — including every chunk of a streamed response, and `response.model` on the Responses API streams.
8. **Enrich `/v1/models`** by fetching the backend model list and exposing one entry per virtual model, with the metadata of the served model and an adapted `reasoning` object (see below).
9. **Provide a `/tokenize` endpoint** that reproduces what the chat endpoint will render — the same model, effort members and reasoning mirror — so its count matches `usage.prompt_tokens` where the backend supports chat-aware tokenization.

## Installation

Requirements: Go 1.24.2 or later

```bash
go build -o deepseek-41f-rp .
```

## Usage

```bash
./deepseek-41f-rp \
  -target "http://127.0.0.1:8000" \
  -served-model "deepseek-ai/DeepSeek-V4.1-Flash" \
  -virtual-model-prefix "deepseek41f" \
  -enable-extended-models
```

Or using environment variables:

```bash
export DEEPSEEK41F_RP_TARGET="http://127.0.0.1:8000"
export DEEPSEEK41F_RP_SERVED_MODEL_NAME="deepseek-ai/DeepSeek-V4.1-Flash"
export DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS="true"
./deepseek-41f-rp
```

## Configuration

Configure the proxy using command-line flags or environment variables. A set environment variable always wins over the flag value: `-served-model` reads `DEEPSEEK41F_RP_SERVED_MODEL_NAME`, every other flag reads `DEEPSEEK41F_RP_<UPPER_SNAKE_FLAG>`. An environment variable set to the empty string overrides a string flag with the empty string, while an empty or unparseable value for an integer or boolean flag is an error at startup.

| Flag | Environment Variable | Default | Description |
|------|---------------------|---------|-------------|
| `-listen` | `DEEPSEEK41F_RP_LISTEN` | `0.0.0.0` | IP address to listen on |
| `-port` | `DEEPSEEK41F_RP_PORT` | `9000` | Port to listen on (1–65535) |
| `-target` | `DEEPSEEK41F_RP_TARGET` | `http://127.0.0.1:8000` | Backend origin; a base path in this URL is prefixed to every forwarded path in its escaped form, joined with a single slash after its unescaped `.` and `..` segments and repeated slashes are cleaned and its trailing slash dropped |
| `-loglevel` | `DEEPSEEK41F_RP_LOGLEVEL` | `INFO` | Log level (COMPLETE, DEBUG, INFO, WARN, ERROR); an unknown value falls back to INFO |
| `-served-model` | `DEEPSEEK41F_RP_SERVED_MODEL_NAME` | (required) | Backend model name to use in outgoing requests |
| `-virtual-model-prefix` | `DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX` | `deepseek41f` | Prefix for virtual model names |
| `-enable-extended-models` | `DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS` | `false` | Expose `<prefix>-instruct` and the six `<prefix>-thinking-<level>` models |
| `-enforce-sampling-params` | `DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS` | `false` | `false`: only fill the `temperature`/`top_p` the client omitted. `true`: always set both to 1.0 |
| `-chat-reasoning-effort` | `DEEPSEEK41F_RP_CHAT_REASONING_EFFORT` | `false` | `false`: send `none` for reasoning off. `true`: send the chat template's own value `chat` |

The proxy refuses to start with an empty served model name, an empty virtual model prefix, an empty listen address, an empty target, an empty log level, or a port outside 1–65535.

### Virtual Models

With `-enable-extended-models=false` the registry holds exactly one model, the base model `<prefix>`. With `-enable-extended-models=true` it holds eight:

| Model | Reasoning effort |
|-------|------------------|
| `<prefix>` | from the request; `50` when the request carries none; `none` for a request that asks for reasoning off |
| `<prefix>-instruct` | `none` (or `chat` with `-chat-reasoning-effort`), whatever the request asked for |
| `<prefix>-thinking-minimal` | `18` |
| `<prefix>-thinking-low` | `27` |
| `<prefix>-thinking-medium` | `50` |
| `<prefix>-thinking-high` | `61` |
| `<prefix>-thinking-xhigh` | `84` |
| `<prefix>-thinking-max` | `100` |

A fixed model ignores the effort in the request entirely — a valid value, an invalid value and no value at all all give the model's own effort, and an invalid value is *not* refused there (only the base model validates its effort input).

**Golden rule:** a fixed model always uses its own reasoning effort. This allows clients that cannot express a reasoning effort to reach a predefined reasoning profile by simply selecting the model.

### Request Routing

- **`POST /v1/chat/completions`**: virtual model validated and swapped; effort members rewritten as `chat_template_kwargs.reasoning_effort`; `temperature`/`top_p` applied; request reasoning mirrored. Non-streaming responses get the model name and the reasoning mirror; streams are rewritten event by event.
- **`POST /v1/responses`**: virtual model validated and swapped; effort members rewritten as `reasoning.effort`; `temperature`/`top_p` applied. Responses carry their effort in the `reasoning` object; nothing else of the Responses API is touched (`input`, `tools`, `instructions`, `previous_response_id`, ... are forwarded untouched) and the request reasoning mirror does not apply.
- **`POST /v1/completions`**: text completions have no chat template and no reasoning channel, so the virtual model is validated, the model name swapped and the model name fixed in the response. Nothing else is touched: no effort member is stripped, changed or added.
- **`POST /tokenize`**: a request whose body carries a `messages` array and names a virtual model gets the chat transforms (model swap, effort members as `chat_template_kwargs.reasoning_effort`, request reasoning mirror). Any other body — a raw `prompt`, `content`, or a `messages` that is not an array — only gets the model name. A `model` member that is absent or empty is accepted and replaced by the served model; a present `model` that is not a string, or a non-empty string that is not a virtual model, is refused with HTTP 400.
- **`GET /v1/models`**: the backend model list enriched with the virtual models.
- **`GET /health`**: `{"status":"healthy"}`.
- **All other paths**: forwarded to the backend with their method, path (percent-encoding and trailing slash preserved) prefixed by the base path of `-target` when it has one, in its escaped form and cleaned as the paragraph below describes, query, headers and body unchanged—`Host` excepted, set to the `-target` host; the backend's status, headers and body come back unchanged.

Each of the five fixed routes asks the backend for its own literal path — `/v1/chat/completions`, `/v1/responses`, `/v1/completions`, `/tokenize`, `/v1/models` — whatever percent-encoding the client used to spell the request path, prefixed by the base path of `-target` when it has one, in its escaped form (percent-encoding included) just as on the catch-all; only the catch-all forwards the path as the client spelled it. On the fixed routes and on the catch-all alike, that prefix is joined with a single slash, a trailing slash on the base path is dropped, and the unescaped `.` and `..` segments and repeated slashes in the base path are cleaned — a `-target` of `http://backend:8000/base/` asks the backend for `/base/v1/models` on `GET /v1/models`, a `-target` of `http://backend:8000/a/../b` asks for `/b/v1/models`, and one of `http://backend:8000/a//b` asks for `/a/b/v1/models` — while the base path's percent-encoding is kept, so a `-target` of `http://backend:8000/a/%2E%2E/b` asks for `/a/%2E%2E/b/v1/models`, and a trailing slash the client sent on the catch-all is kept.

A request body that is not a single JSON object — including the JSON value `null` — is refused with HTTP 400 on the four JSON POST routes, before anything else is looked at. A missing, non-string or unknown `model` on `/v1/chat/completions`, `/v1/responses` or `/v1/completions` is refused with HTTP 400, and no request is made to the backend.

### `chat_template_kwargs` Must Be an Object

On `/v1/chat/completions`, on `/v1/responses`, and on a `/tokenize` messages-form request naming a virtual model, a `chat_template_kwargs` member that is present and is neither a JSON object nor JSON `null` is refused with HTTP 400. A `null` value is accepted and treated as an empty object.

### Sampling Parameters

| `-enforce-sampling-params` | Behaviour |
|----------------------------|-----------|
| `false` (default) | set `temperature` 1.0 and `top_p` 1.0 only when the client omitted them |
| `true` | always set `temperature` 1.0 and `top_p` 1.0 |

Only those two members are ever written, on `/v1/chat/completions` and `/v1/responses`, for every virtual model. Any other sampling member the client sent is forwarded untouched.

### Response Rewriting

- **Non-streaming `/v1/chat/completions`**: a string `model` member becomes the virtual model name, and every `choices[].message` object gets the reasoning mirror. Everything else is unchanged.
- **Streaming `/v1/chat/completions`**: every SSE data line whose payload is a JSON object with a string `model` member is rewritten — the `model` becomes the virtual model name and each `choices[].delta` gets the reasoning mirror — and re-serialised as `data: ` followed by its JSON. Every other line (event names, comments such as `: keep-alive`, blank separators, `[DONE]`, and data lines whose payload is not such an object) is relayed unchanged and in order.
- **`/v1/responses`**: a string top-level `model` member is set to the virtual model name; on a stream, a data line whose payload carries a `response` object with a string `model` member has that `response.model` set, and every other line is relayed unchanged.
- **`/v1/completions`**: a string top-level `model` member, or a string `model` member of a stream chunk, is set to the virtual model name; nothing else changes.
- **A rewritten SSE data line keeps the line terminator bytes the backend sent**: an event the backend terminated with a blank line keeps its LF bytes, and a final line the backend left unterminated stays unterminated.
- **A success body that is not a JSON object** (on the three completion routes) is relayed to the client byte for byte, with its status and headers.
- **Backend errors** are relayed unchanged on every route: same status code, same headers with hop-by-hop headers removed, same body bytes. The proxy does not translate backend validation errors.
- **Hop-by-hop headers** (`Connection`, `Keep-Alive`, `Proxy-Authenticate`, `Proxy-Authorization`, `Te`, `Trailer`, `Transfer-Encoding`, `Upgrade`) are never forwarded in either direction.

### `/v1/models` Enrichment

The proxy fetches `GET /v1/models` from the backend and exposes one entry per virtual model in `data`. Each entry is a clone of the served model's entry with its `id` set to the virtual model name; every other member is copied verbatim. Every other top-level member of the backend body is left as it was, apart from `data` and the `models` member of a backend that lists its models under that key: both carry the virtual entries, as described below.

The served model's entry is read from the backend's **reference list**: its top-level `models` member when that member is a JSON array (as Basalt lists them), and otherwise its `data` member when that member is a JSON array. A body with neither has no reference list.

When the served model's entry carries a JSON object `reasoning`, that object is adapted per model class:

| Entry | `reasoning` |
|-------|-------------|
| `<prefix>` | `supported_efforts` = `["none","minimal","low","medium","high","xhigh","max"]`, `default_effort` = `"medium"`, other members preserved |
| `<prefix>-instruct` | the `reasoning` member is removed |
| `<prefix>-thinking-<level>` | `supported_efforts` = `[<level>]`, `default_effort` = `<level>`, other members preserved |

The proxy only corrects what the backend sends: when the served entry has no `reasoning` member, no entry gains one, and a `reasoning` member that is not a JSON object is copied unchanged. A backend that lists its models under a top-level `models` member — as Basalt does — has that `models` member in the proxy response rewritten to equal `data`, the adapted virtual model entries, so both keys list the same models; that rewrite applies whenever the reference list holds the served entry, including a body with a `models` member and no `data` member or an empty `data` array, which is enriched from `models`. A body relayed unchanged because it has no reference list or an empty one keeps the backend's own `models` member, and a backend without a `models` member gets none.

Edge cases: a backend body with no reference list, or an empty reference list, is relayed unchanged with the backend's status code — that covers a body with neither a `models` nor a `data` member, a non-array `models` with no array `data`, an empty `models` array, an empty `data` array, and a `data` member that is not an array when there is no `models` array. A reference list that does not contain the `-served-model` entry is answered with HTTP 502. A success body that is not a JSON object (non-JSON text, an array, `null`) is answered with HTTP 500. Entry order is unspecified, and metadata members are cloned without any normalization (`max_model_len` from vLLM, `context_length`/`basalt`/`kv` from Basalt).

## Known Backend Limitations

These are properties of the backends, not of the proxy. The proxy relays what they answer.

- **`/v1/completions` is raw continuation on both backends.** There is no chat template and no reasoning channel: no think-tag delimiters, no reasoning member in the response, and no reasoning breakdown in `usage` (`completion_tokens_details` is `null` on vLLM, and Basalt returns three bare counters). `reasoning_effort` values such as `none`, `50` and `bogus` return HTTP 200 with an unchanged envelope on both. Output may ramble, repeat or be empty (vLLM returned an empty `text` with `finish_reason: stop` and one completion token for one of two identical calls). Prompt arrays are accepted by vLLM (one response object, one choice per prompt, summed usage) and rejected by Basalt with HTTP 400. The proxy relays the backend response as it is.
- **`/v1/responses` reasoning effort on vLLM 0.35 fails validation.** vLLM's request schema types `reasoning` as OpenAI's `Reasoning`, whose `effort` is a literal of the seven names `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max` (`max` only with a recent OpenAI package). The numeric effort strings this proxy sends for the ladder levels — `"18"`, `"27"`, `"50"`, `"61"`, `"84"`, `"100"`, and any client integer effort — therefore fail request validation with HTTP 400, so on vLLM 0.35 only the proxy's off value `none` passes (`chat` is rejected too). This is a backend validation limit: the proxy keeps sending the numeric values, so it works unchanged on a backend that accepts them. Live `/v1/responses` behaviour on that vLLM build was not verified.
- **Basalt's `/v1/responses` accepts the ladder.** It accepted `none` and `minimal` as reasoning off, and `low`, `medium`, `high`, `xhigh`, `max`, `"50"`, `50` and the numeric strings `"1"`, `"18"`, `"27"`, `"61"`, `"84"`, `"100"` all returned HTTP 200 with the value echoed and reasoning tokens produced; `chat` returned HTTP 400. How the different numeric values affect reasoning depth is unverified.
- **The `chat` off value is rejected by both backends.** With `-chat-reasoning-effort` true the proxy sends the chat template's own value `chat`, which every endpoint tested refuses: Basalt answers HTTP 400, and vLLM answers HTTP 400 at the top level, HTTP 500 inside `chat_template_kwargs` on `/v1/chat/completions` and HTTP 400 inside `chat_template_kwargs` on `/tokenize`. Leave the option off unless the backend accepts the template's own value.
- **On Basalt, `/tokenize` is a raw-string tokenizer only.** It accepts `{"content": "..."}` and answers `{"tokens": [...]}` with no `count` field and no message support, so a messages-form `/tokenize` request gets the backend's HTTP 400. Basalt's `/v1/messages/count_tokens` ignores effort, `chat_template_kwargs` and reasoning members, and its `input_tokens` does not match the mode-dependent chat `prompt_tokens`; the proxy provides no chat-prompt token counting there.
- **On vLLM, `/tokenize` parity with chat `usage.prompt_tokens` is not guaranteed.** It was measured only on a few payloads (a default request, a request with reasoning off, a request with a low effort, and one with an explicit numeric `chat_template_kwargs.reasoning_effort`), all of which matched. Assistant `reasoning_content`/`reasoning` is not rendered by that endpoint, and there is no guarantee for arbitrary messages, templates or other vLLM versions.
- **Session affinity is the backend's business.** The proxy forwards every non-hop-by-hop header — `Host` excepted, set to the `-target` host — and every unknown body member unchanged, and guarantees no session affinity of its own; whether a backend binds a request to a session is up to that backend.
- **Reasoning fields are mirrored without inventing any.** A response whose messages carry no reasoning at all is relayed without reasoning members, and a backend error is relayed with its own text.
- **Transport and stream limits.** There are no global request or response timeouts (a client disconnect propagates upstream); streaming responses are relayed event by event with a 10 MiB per-event buffer; SSE events are split on LF blank lines, so a backend that delimits SSE with CRLF is not covered by the streaming guarantees; a streaming response that fails after its headers were sent ends at the point of failure and the proxy adds no error status or body; a request path that is not in canonical form is answered with HTTP 307 by the router before any handler runs, and `GET` patterns also match `HEAD`.

## OpenAI SDK Examples

### Base model (the client controls the reasoning effort)

Pick the base model and, if you want, a reasoning effort. The proxy writes the numeric effort the backend understands:

```python
completion = client.chat.completions.create(
    model="deepseek41f",
    messages=messages,
    reasoning_effort="high",   # sent to the backend as chat_template_kwargs.reasoning_effort = 61
    stream=True,
    stream_options={"include_usage": True},
)
```

Omit `reasoning_effort` to get the midpoint (`50`). Send `reasoning_effort="none"` for a non-reasoning answer.

### Fixed model (the effort is enforced by the proxy)

For clients that expose a limited or mismatched set of `reasoning_effort` levels, use a fixed model. The proxy sets the effort automatically — any value the client sends is ignored and removed:

```python
completion = client.chat.completions.create(
    model="deepseek41f-thinking-medium",   # reasoning_effort = 50 is automatic
    messages=messages,
    stream=True,
    stream_options={"include_usage": True},
)
```

### Responses API

```python
response = client.responses.create(
    model="deepseek41f",
    input="Explain what a prefix cache is in one sentence.",
    reasoning={"effort": "low"},   # sent to the backend as reasoning.effort = "27"
)
```

The proxy writes `reasoning.effort` as a JSON string (the ladder number, or the off value); other members of the `reasoning` object are preserved. See the vLLM limitation above before relying on this endpoint with a backend whose schema only accepts the seven names.

### Reading the reasoning text

Every non-empty reasoning the backend reports comes back in both `reasoning_content` and `reasoning` (and in both members of every streamed delta), so a client reads whichever field it knows. When the backend reports no reasoning, neither member is present.

## Token Counting

`/tokenize` on a vLLM backend applies the model's chat template and tokenizes the result, so a messages-form request must render the same prompt the chat endpoint would. The proxy therefore applies the same transforms to a `/tokenize` messages-form request that it applies to a chat request:

| Request shape | What the proxy changes |
|---|---|
| `{"model": "<virtual>", "messages": [...]}` | model name, effort members (as `chat_template_kwargs.reasoning_effort`), reasoning mirror |
| `{"model": "<virtual>", "prompt": "..."}` | model name only |
| `{"model": "<virtual>", "content": "..."}` | model name only |
| no `model`, or `"model": ""` | `model` is set to the served model; nothing else |

Messages and tools must be in Chat Completions API format (a list of dictionaries with `role` and `content` keys). Two behaviours of that endpoint are compensated rather than fixed: vLLM's `/tokenize` ignores the top-level `reasoning_effort` (the proxy sends `chat_template_kwargs.reasoning_effort` instead) and ignores `message.reasoning_content` (the proxy mirrors it into `message.reasoning`, the field the template renders as thinking history). Neither is guaranteed for arbitrary messages, templates or backend versions — see the limitations above. On a backend whose `/tokenize` only takes a raw string (Basalt), a messages-form request gets the backend's HTTP 400, relayed as it is.

## Health Check

- **`GET /health`**: Returns `{"status":"healthy"}` for Docker health checks

## Log Levels

The proxy supports the following log levels:

| Level | Description |
|-------|-------------|
| `COMPLETE` | Most verbose - includes full HTTP request/response dumps |
| `DEBUG` | Debug information including parameter application details |
| `INFO` | General operational information |
| `WARN` | Warning messages |
| `ERROR` | Error messages only |

When set to `COMPLETE`, the proxy will log full HTTP request and response bodies, which is useful for debugging but very verbose.

⚠️ **Privacy Warning**: LLM requests often contain sensitive or personal data (conversation history, personal information, confidential content). The `COMPLETE` log level will expose all this data in plaintext. Only enable it in secure, non-production environments or ensure logs are properly secured and retained temporarily.

## systemd Integration

The proxy includes native systemd support for production deployments:

- **Type**: `notify` - The proxy signals readiness to systemd automatically
- **Status Updates**: Sends periodic status updates to systemd showing processed request counts
- **Graceful Shutdown**: Properly signals systemd when stopping
- **Journald Logging**: Structured logging output is compatible with journald

Example systemd unit file:

```ini
[Unit]
Description=DeepSeek v4.1 Flash Reverse Proxy
After=network.target

[Service]
Type=notify
User=deepseek-41f-rp
Group=deepseek-41f-rp
ExecStart=/usr/local/bin/deepseek-41f-rp -served-model "deepseek-ai/DeepSeek-V4.1-Flash" -virtual-model-prefix "deepseek41f" -enable-extended-models
Restart=on-failure
Environment=DEEPSEEK41F_RP_LOGLEVEL=INFO

[Install]
WantedBy=multi-user.target
```

⚠️ **Security Best Practice**: Always run the proxy under a dedicated, unprivileged user account (e.g., `deepseek-41f-rp`). Never run as root. Create the user with:
```bash
sudo useradd --system --no-create-home --shell /usr/sbin/nologin deepseek-41f-rp
sudo chown deepseek-41f-rp:deepseek-41f-rp /usr/local/bin/deepseek-41f-rp
```

## Graceful Shutdown

The server supports graceful shutdown with a 3-minute timeout to allow in-flight requests to complete. Send `SIGINT` or `SIGTERM` to initiate shutdown. When running under systemd, the proxy will automatically signal the service manager when ready and during shutdown.

## Testing

```bash
# Same gate as CI
go vet ./... && go test -race ./...
```

The unit suite is hermetic: the backend is an `httptest` server (or an HTTP transport) inside the test process, so it needs no network, no credentials and no backend. It covers configuration loading and validation, the virtual model registry, the model swap, the effort mapping and rejection rules, the effort member stripping, the sampling policy, the reasoning mirror, the response and stream rewrites, the request paths forwarded to the backend (the escaped spelling on the catch-all, the literal route path on the five fixed routes, under a plain and under a percent-encoded `-target` base path), the `/tokenize` and `/v1/models` transforms, the backend error relay, the body limit and the failure statuses, including a stream that fails after its status was sent.

Count-level equality between `/tokenize` and chat `usage.prompt_tokens` needs a live backend and is gated on an environment variable:

```bash
set -a; . ./.backend.env; set +a   # VLLM_BASE_URL, VLLM_API_KEY (gitignored)
DEEPSEEK41F_RP_TEST_TARGET_URL="$VLLM_BASE_URL" go test -run Integration -v .
# optional overrides:
# DEEPSEEK41F_RP_TEST_SERVED_MODEL=deepseek-ai/DeepSeek-V4.1-Flash
# DEEPSEEK41F_RP_TEST_API_KEY=...   (falls back to VLLM_API_KEY)
```

These integration tests generate with `max_tokens: 1` and assert relative equality between `/tokenize` and `usage.prompt_tokens`, never absolute numbers, so they stay portable across tokenizers and model revisions.

## License

MIT License - see [LICENSE](LICENSE) file for details.
