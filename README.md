# DeepSeek v4.1 Flash Reverse Proxy

Put the whole DeepSeek v4.1 Flash reasoning scale inside your OpenAI client.

DeepSeek v4.1 Flash reasons by default and has an internal reasoning-effort dial from 1 to 100. Clients ask for an effort the standard way — `reasoning_effort` on Chat Completions, `reasoning.effort` on Responses — and DeepSeek's own three string efforts reach only three points of that dial: `low` at 50, `high` at 75, `max` at 100. Nothing below the midpoint, nothing in between. Clients can send other pseudo-standard names some hardcode (`minimal`, `xhigh`, ...), but they do not work on DeepSeek — worse, they can silently select the default — and almost no UI lets you send a raw integer string; that takes the API.

**deepseek-41f-rp** is a lightweight HTTP reverse proxy that sits in front of an OpenAI-compatible backend serving DeepSeek v4.1 Flash (a vLLM gateway or Basalt). It reads the effort your client asked for where its API puts it — it does not forward that field as sent — and maps the standard effort ladder onto points of the model's scale: `minimal` 18, `low` 27, `medium` 50, `high` 61, `xhigh` 84, `max` 100, with `none` or `chat` for reasoning off. The backend receives the number a level stands for, so the ladder spreads across the 1–100 scale instead of clustering at 50, 75 and 100, and a request that names no effort gets the midpoint `50`. A whole number from 1 to 100 is accepted as well, for reaching any other point of the dial.

Optionally, `--enable-extended-models` also publishes the effort levels and the non-reasoning model as preset model names (`<prefix>-thinking-<level>` and `<prefix>-instruct`), a shortcut for a background or secondary client that cannot send a reasoning effort at all; a client that can pick an effort does not need it.

## Features

- **The full reasoning ladder, mapped to DeepSeek's 1–100 scale** — `minimal`, `low`, `medium`, `high`, `xhigh` and `max`, plus any whole number from 1 to 100.
- **Reasoning off on request** — `none`, `chat`, or, with `--enable-extended-models`, the `<prefix>-instruct` model.
- **Preset model names** (`--enable-extended-models`) for clients that cannot send a reasoning effort at all.
- **One backend, all the OpenAI-compatible routes** — Chat Completions, Responses, Completions, Tokenize and Models, with streaming relayed as it arrives.
- **Other backend models pass through** — a non-empty model name that is neither a virtual model nor the served model name is forwarded to the backend unchanged, and its answer comes back as the backend sent it; the served model name itself is refused with HTTP 400 — unless it is also a virtual model name, since a virtual model name is recognized first — and an absent or empty `model` is never forwarded: the three completion routes answer it with HTTP 400, and `/tokenize` fills the served model name in instead.
- **The model name you asked for** in every response and every streamed chunk of a virtual model.
- **Reasoning text in both fields** — `reasoning_content` and `reasoning` — so a client finds it whichever it reads.
- **DeepSeek's recommended sampling values** applied automatically.
- **Token counting** through the backend's own tokenizer, on the same prompt a chat request builds.
- **Graceful shutdown** with a 3-minute drain, and native systemd support: ready notification, status line, journald logging.

## Installation

Pick one of the four ways in.

### Release archive

A published release on the [Releases page](https://github.com/hekmon/deepseek-41f-rp/releases) carries a Linux archive per architecture — `deepseek-41f-rp_<version>_linux_amd64.zip` and `deepseek-41f-rp_<version>_linux_arm64.zip` — with a `deepseek-41f-rp_<version>_SHA256SUMS` file beside them. Each archive holds the `deepseek-41f-rp` binary and, under `contrib/systemd/`, the systemd unit and its example environment file.

```bash
unzip deepseek-41f-rp_<version>_linux_amd64.zip
sudo install -Dm755 ./deepseek-41f-rp /usr/local/bin/deepseek-41f-rp
```

### Build from source

Requires Go 1.26 or later.

```bash
go build -o deepseek-41f-rp .
```

### Container image

`ghcr.io/hekmon/deepseek-41f-rp`, with `:latest` following the stable releases. See [Docker](#docker).

### systemd service

The unit file and its environment file, installed at `/etc/systemd/system/deepseek-41f-rp.service` and `/etc/deepseek-41f-rp.env`. See [systemd Integration](#systemd-integration).

## Usage

```bash
./deepseek-41f-rp \
  --target "http://127.0.0.1:8000" \
  --served-model "deepseek-ai/DeepSeek-V4.1-Flash" \
  --virtual-model-prefix "deepseek41f"
```

Or using environment variables:

```bash
export DEEPSEEK41F_RP_TARGET="http://127.0.0.1:8000"
export DEEPSEEK41F_RP_SERVED_MODEL_NAME="deepseek-ai/DeepSeek-V4.1-Flash"
./deepseek-41f-rp
```

Point your client at the proxy root `http://localhost:9000`: the OpenAI-compatible endpoints live under `/v1`, so an OpenAI SDK's `base_url` is `http://localhost:9000/v1` (the SDK appends `/chat/completions`), while `/tokenize` and `/health` are served at the root, as on vLLM. Use the base model `<prefix>`; add `--enable-extended-models` only if you also want the preset model names described under [Virtual Models](#virtual-models).

`--help` (or `-h`) lists the options and `--version` (or `-v`) prints the version and exits; neither starts the proxy. The flags and their environment variables are listed under [Configuration](#configuration).

## Configuration

Configure the proxy with command-line flags or environment variables. Each flag reads one environment variable — `--served-model` reads `DEEPSEEK41F_RP_SERVED_MODEL_NAME`, every other flag reads `DEEPSEEK41F_RP_<UPPER_SNAKE_FLAG>` — and a variable that exists supplies the default of its flag: leave the flag out and the variable's value is used, give the flag and its value wins, even when the variable holds something else, holds nothing, or holds what the flag's type cannot read. `--help` shows those values: with a variable set, the help prints it as its flag's default in place of the compiled default listed in the table below.

A string variable is taken literally, the empty string included: `DEEPSEEK41F_RP_TARGET=""` with no `--target` leaves the target empty, which the proxy refuses to start with. An integer or boolean variable that exists and is empty or unparseable stops the proxy at startup, while an explicit flag is read without the variable ever being parsed.

| Flag | Environment Variable | Default | Description |
|------|---------------------|---------|-------------|
| `--listen` | `DEEPSEEK41F_RP_LISTEN` | `0.0.0.0` | IP address to listen on |
| `--port` | `DEEPSEEK41F_RP_PORT` | `9000` | Port to listen on (1–65535) |
| `--target` | `DEEPSEEK41F_RP_TARGET` | `http://127.0.0.1:8000` | The backend to forward to: an `http` or `https` URL naming a host, with no username or password in it, and an optional base path that prefixes every forwarded path |
| `--loglevel` | `DEEPSEEK41F_RP_LOGLEVEL` | `INFO` | Log level (COMPLETE, DEBUG, INFO, WARN, ERROR); an unknown value falls back to INFO |
| `--served-model` | `DEEPSEEK41F_RP_SERVED_MODEL_NAME` | (required) | Backend model name the proxy forwards as |
| `--virtual-model-prefix` | `DEEPSEEK41F_RP_VIRTUAL_MODEL_PREFIX` | `deepseek41f` | Prefix for the virtual model names |
| `--enable-extended-models` | `DEEPSEEK41F_RP_ENABLE_EXTENDED_MODELS` | `false` | Optional preset models: also expose `<prefix>-instruct` and the six `<prefix>-thinking-<level>` names, which pick the effort by model name for clients that cannot send one |
| `--enforce-sampling-params` | `DEEPSEEK41F_RP_ENFORCE_SAMPLING_PARAMS` | `false` | `false`: fill only the `temperature`/`top_p` the client omitted. `true`: always set both to 1.0 |
| `--chat-reasoning-effort` | `DEEPSEEK41F_RP_CHAT_REASONING_EFFORT` | `false` | `false`: ask for reasoning off with `none`. `true`: use the chat template's own value `chat` |

The proxy refuses to start with an empty served model name, virtual model prefix, listen address, target or log level, with a port outside 1–65535, or with a `--target` that is not a parsable `http` or `https` URL naming a host — `backend.test:8000`, `ftp://backend.test`, `http://` and `http://[::1` are all refused. A `--target` carrying credentials is refused as well: a URL with a username or a password in it, `http://user:pass@backend.test:8000` or `http://user@backend.test:8000`, stops the proxy at startup, and the error repeats neither the username nor the password — nor does the error of a target that cannot be parsed at all. The proxy never sends a target's credentials anywhere, so a target carrying them is a configuration error it reports rather than a value it drops silently. A base path in the URL is kept and prefixes every forwarded path. Each flag may be given only once: a repeated flag is refused at startup rather than silently taking the last value. An argument that is not a flag is refused as well, so a boolean flag takes its value as `--flag=false`, never as `--flag false`. Flags are written `--flag` here; the single-dash `-flag` spelling is accepted as well.

## Docker

```bash
docker run -d --name deepseek-41f-rp \
  -p 9000:9000 \
  -e DEEPSEEK41F_RP_TARGET="http://your-backend:8000" \
  -e DEEPSEEK41F_RP_SERVED_MODEL_NAME="deepseek-ai/DeepSeek-V4.1-Flash" \
  ghcr.io/hekmon/deepseek-41f-rp:latest
```

The image bakes no configuration in: it sets no `DEEPSEEK41F_RP_*` variable, and in particular no served model, without which the proxy refuses to start — a container started without `DEEPSEEK41F_RP_SERVED_MODEL_NAME` exits 1 on `load config: served model name cannot be empty`. The `--target` default of `http://127.0.0.1:8000` points at the container itself from inside it, so give it the backend as well. Everything comes from flags or `DEEPSEEK41F_RP_*` variables: the proxy reads no configuration file.

`your-backend` is a host the container can reach. `-p 9000:9000` publishes the port the proxy listens on inside the container, 9000 by default; if you give it another port, publish that one — `-p 8080:8080 -e DEEPSEEK41F_RP_PORT=8080`. The image's `HEALTHCHECK` follows the port, probing `http://localhost:${DEEPSEEK41F_RP_PORT:-9000}/health`.

Stopping a container is a graceful shutdown of the proxy, which asks up to 3 minutes for the requests in flight to end ([Graceful Shutdown](#graceful-shutdown)), and Docker's own default is far shorter: `docker stop` sends `SIGTERM` and kills the container 10 seconds later, which cuts off a long response the proxy was still draining. Give the stop the time the drain needs, either per command:

```bash
docker stop -t 180 deepseek-41f-rp
```

or on the container's own configuration, with `--stop-timeout 180` on `docker run`. Docker Compose takes the same wait from the service's `stop_grace_period`, 10 seconds when the file leaves it unset, so a Compose file starts the service with:

```yaml
services:
  deepseek-41f-rp:
    image: ghcr.io/hekmon/deepseek-41f-rp:latest
    environment:
      DEEPSEEK41F_RP_TARGET: http://your-backend:8000
      DEEPSEEK41F_RP_SERVED_MODEL_NAME: deepseek-ai/DeepSeek-V4.1-Flash
    ports:
      - "9000:9000"
    stop_grace_period: 3m
```

A second `SIGTERM` or `SIGINT` during the drain ends the process at once, so a stop that is too short can always be repeated to stop the container sooner.

## systemd Integration

The proxy has native systemd support for production deployments:

- **Ready notification** (`Type=notify`): the proxy tells systemd it is ready once its listening port is bound and it is serving requests, so `systemctl start` returns on a proxy that answers. A startup that fails, the port already in use for example, exits without telling systemd anything, so `systemctl start` reports the failure.
- **Status**: `systemctl status` shows a one-line status of the running proxy — the listening address, the number of requests served and the number of requests modified.
- **Graceful shutdown**: on `SIGINT` or `SIGTERM` the proxy tells systemd it is stopping before it drains, then lets the requests in flight end for up to 3 minutes. Set `TimeoutStopSec` to at least that grace period (180 seconds; the systemd default of 90 seconds is shorter), so that systemd does not kill the proxy while it drains.
- **journald logging**: log lines go to standard error as text. When standard error is the journal, each line carries a syslog priority prefix instead of its own time and level, which the journal records itself: `journalctl` colours warnings and errors, and `journalctl -p warning` filters them. Anywhere else, standard error included when it goes to a terminal or to a file, the lines keep their time and level.

The unit and its configuration live in [`contrib/systemd/`](contrib/systemd):

- **`contrib/systemd/deepseek-41f-rp.service`** — a `Type=notify` unit with `TimeoutStopSec=180` covering the drain, and journald output. The proxy writes nothing to disk, so the unit declares no state, log or runtime directory.
- **`contrib/systemd/deepseek-41f-rp.env`** — the example configuration for `/etc/deepseek-41f-rp.env`: it sets the backend (`DEEPSEEK41F_RP_TARGET`) and the model the backend serves (`DEEPSEEK41F_RP_SERVED_MODEL_NAME`), and lists every other `DEEPSEEK41F_RP_*` setting commented out with its default. The file carries no secrets: the proxy forwards your client's own `Authorization` header upstream.

Install the binary, the unit and the environment file, adjust the backend and model in `/etc/deepseek-41f-rp.env`, and start the service:

```bash
sudo install -Dm755 ./deepseek-41f-rp /usr/local/bin/deepseek-41f-rp
sudo install -Dm644 contrib/systemd/deepseek-41f-rp.service /etc/systemd/system/deepseek-41f-rp.service
sudo install -Dm600 contrib/systemd/deepseek-41f-rp.env /etc/deepseek-41f-rp.env
sudo systemctl daemon-reload
sudo systemctl enable --now deepseek-41f-rp
```

Both files keep those relative paths inside a release archive, so they install straight from a download without a checkout of the source.

The environment file is read when the service starts, and it is required: a missing `/etc/deepseek-41f-rp.env` stops the service at start. Later changes to it take effect with `systemctl restart deepseek-41f-rp` alone — `systemctl daemon-reload` does not reread an environment file and is needed only when the unit file itself changes.

If your systemd is older than a directive the unit file uses, drop the line it does not know and run `systemctl daemon-reload` again.

## Endpoints

| Route | What you get |
|-------|--------------|
| `POST /v1/chat/completions` | Your chosen reasoning effort and the recommended sampling values applied, reasoning text mirrored into both fields, streaming supported |
| `POST /v1/responses` | Your chosen reasoning effort and the recommended sampling values applied, the `model` rewritten to the virtual model name in a normal response and in every streamed event (`response.model`), streaming supported |
| `POST /v1/completions` | The virtual model name swapped only — text completions have no reasoning channel |
| `POST /tokenize` | The virtual model name swapped, and the same effort and reasoning treatment as a chat request when the body carries a `messages` array |
| `GET /v1/models` | The backend's own list, with the served model's entry replaced by one entry per virtual model |
| `GET /health` | `{"status":"healthy"}` |
| any other path | Forwarded to the backend unchanged |

The four JSON routes above also take a `model` name that is neither a virtual model nor the served model name: a non-empty one is forwarded to the backend unchanged and its answer is relayed unchanged ([Other Backend Models](#other-backend-models)). An absent or empty `model` is never forwarded: the three completion routes answer it with HTTP 400, and `/tokenize` fills the served model name in instead.

Routes are matched by method as well as path: the four JSON routes are `POST`, `/v1/models` and `/health` are `GET`, and everything else — any other path, or a known path called with a method its route does not accept, such as a `GET` on a `POST`-only path or a `POST` on `/health` — is forwarded to the backend unchanged. `HEAD` is accepted wherever a `GET` route exists, and the `GET` route answers it.

Requests go to `--target`, and everything the proxy does not need to change travels untouched: your query string, every other body member, and your headers (including `Authorization`), with three exceptions — the hop-by-hop headers are dropped, `Accept-Encoding` is replaced with `identity` on every request the proxy sends to the backend, and the `Host` header is the target's host rather than the one your client sent ([Known Backend Limitations](#known-backend-limitations)). It does not terminate TLS, authenticate clients or rate limit, so it shares the backend's exposure boundary — do not expose the proxy to any network you would not expose the backend to. It is not a load balancer: it forwards to one backend. It neither sets nor strips `X-Forwarded-For`, `Forwarded` or `X-Real-IP`: whatever your client sent in those headers is what the backend receives, so a backend behind the proxy must not trust them to learn who is calling, or the proxy must be reachable only by clients you trust.

Every request the proxy makes to the backend carries `Accept-Encoding: identity`, whatever encoding your client asked for: the client's value is replaced, not forwarded. The proxy compresses no response either, so a client sending `Accept-Encoding: gzip` receives the backend's uncompressed answer, which is a valid HTTP response (a client that advertised gzip has advertised that it accepts an identity one). A backend must honour `identity`: the proxy parses the JSON bodies it rewrites, and a compressed one would not parse. Passthrough and raw `/tokenize` answers are relayed as they came, headers and bytes alike, so whatever the backend sent travels through — the answer to a request naming another backend model included ([Other Backend Models](#other-backend-models)).

On `/v1/chat/completions`, `/v1/responses` and `/v1/completions`, a `model` that is missing, is not a string, is empty or is the served model name itself is answered with HTTP 400 and no request reaches the backend. `/tokenize` answers HTTP 400 for a `model` that is not a string or that is the served model name, and fills in the served model when `model` is absent or empty. A virtual model name is recognized before the served model name, so a `--served-model` that is also a virtual model name is served as that virtual model instead of refused. Every other `model` name is another backend model, forwarded unchanged ([Other Backend Models](#other-backend-models)). A reasoning effort value the proxy cannot read is answered with HTTP 400 on the base model of Chat Completions, Responses and a messages-form `/tokenize` naming a virtual model; it is not read on `/v1/completions` or a raw-form `/tokenize`, where only the model name is handled. A redirect the backend answers with is relayed to your client, never followed by the proxy. A backend error comes back with the backend's own status code and text — unless the proxy cannot relay it, a body over the 100 MiB cap it reads into memory for one ([Known Backend Limitations](#known-backend-limitations)), which it answers itself with HTTP 502.

## Virtual Models

The prefix (`deepseek41f`) is customizable with `--virtual-model-prefix` to tell deployments apart.

The base model `<prefix>` does the real work: it takes the reasoning effort from the request — the whole ladder, `none` or `chat` for off, or any whole number from 1 to 100 — so nothing has to be enabled for it.

The table below lists the base model `<prefix>` alongside the preset models that `--enable-extended-models` adds, the optional shortcut for clients that cannot send a reasoning effort at all. Each preset model has its effort fixed in its name, so selecting the model is enough:

| Model | Reasoning effort used |
|-------|-----------------------|
| `<prefix>` | From the request (`reasoning_effort` on Chat Completions, `reasoning.effort` on Responses); `medium` when the request doesn't send one; off when the request asks for reasoning off |
| `<prefix>-instruct` | Off, whatever the request asked for |
| `<prefix>-thinking-minimal` | `minimal` |
| `<prefix>-thinking-low` | `low` |
| `<prefix>-thinking-medium` | `medium` |
| `<prefix>-thinking-high` | `high` |
| `<prefix>-thinking-xhigh` | `xhigh` |
| `<prefix>-thinking-max` | `max` |

With `--enable-extended-models=false` only the base model `<prefix>` is served. With `--enable-extended-models=true` all eight are.

Preset models are not aimed at clients that already let you pick a reasoning effort. They are a bridge for the background or secondary ones that cannot send one — a fast model an editor uses for conversation titles or commit messages, or a memory/dreaming backend making calls of its own — where naming the model is the only lever available. You may not need them at all.

A preset model always uses its own reasoning effort: a value the client sends is ignored there, never rejected.

## Other Backend Models

A `model` name the proxy does not serve is yours to send: a non-empty one reaches the backend exactly as you sent it. On `POST /v1/chat/completions`, `POST /v1/responses`, `POST /v1/completions` and `POST /tokenize`, a non-empty name that is neither a virtual model ([Virtual Models](#virtual-models)) nor the served model name is forwarded unchanged — the model name, and every effort, thinking, sampling, `chat_template_kwargs`, `reasoning` and message member with it — and the backend's answer comes back unchanged too: its status, its headers and its body, streamed as the backend sends it, with no model name rewritten, no reasoning mirrored and no size cap. The served model name itself, and a `model` that is missing, empty or not a JSON string, are not forwarded: they are the two cases listed below.

The backend is the authority on such a name. The proxy keeps no list of the models its backend serves and caches nothing of it, so a name the backend does not know comes back as the backend's own error.

None of the virtual-model treatment applies to those requests: an effort your client sends is not read, mapped or removed, no sampling value is set or enforced, a `chat_template_kwargs` or `reasoning` member of any shape is passed on as it came, and the reasoning in your conversation history is left as it is.

Two names are not forwarded:

- **The served model name itself** (`--served-model`) is answered with HTTP 400 on all four routes. The proxy serves that model under its virtual names — ask for `<prefix>`, or for a preset name — and the backend's own name for it is not an alias of them. The one exception is a served model name that is itself a virtual model name: a virtual model name is recognized first, so a `--served-model` equal to the prefix, or to a preset name with `--enable-extended-models`, is served as that virtual model and not refused.
- **A `model` that is missing, empty or not a JSON string** is answered with HTTP 400 on Chat Completions, Responses and Completions, and nothing reaches the backend. `/tokenize` fills the served model in for an absent or empty `model` instead, and answers HTTP 400 for a `model` that is present and is not a JSON string ([Token Counting](#token-counting)).

A backend model whose id happens to be one of the virtual model names is not reachable through that name: the virtual model wins and the proxy serves the request itself. With `--enable-extended-models` off, a preset name such as `<prefix>-thinking-low` is not a virtual model either, so the proxy forwards it to the backend, which decides what it is — unless the same string is your `--served-model`, which is answered with HTTP 400 on all four routes.

## Reasoning Effort

### Levels

Pick a level and the proxy sends the number the backends understand:

| Level | Number sent |
|-------|-------------|
| `minimal` | `18` |
| `low` | `27` |
| `medium` | `50` (also the default when you don't send one) |
| `high` | `61` |
| `xhigh` | `84` |
| `max` | `100` |

A client may equally send a whole number between 1 and 100 as a string (`"7"`, `"100"`), which is passed through as that number. Anything else — an unknown name, `0`, `101`, `018`, a JSON number, a boolean, `null`, an array or an object — is refused with HTTP 400 on the base model and never reaches the backend. On a preset model the effort value your client sends is never read, so it is neither honoured nor refused.

Where the value is read from:

- **Chat Completions:** the top-level `reasoning_effort` member of the request.
- **Responses:** the `effort` member of the request's `reasoning` object. Other members of that object are kept. A `reasoning` member that is absent or `null` is treated as an empty object; one that is present and is neither an object nor `null` is refused with HTTP 400.

Both routes send the effort as the backend expects it and remove any effort or thinking member your client sent, so the effort your chosen model calls for is always the one applied. Every other `chat_template_kwargs` member you send is kept; a `chat_template_kwargs` that is present and neither an object nor `null` is refused with HTTP 400, on both routes and on a messages-form `/tokenize` request naming a virtual model.

### Reasoning off

Ask for reasoning off with `none` or `chat`, either as the effort value or, with the preset models enabled, by selecting `<prefix>-instruct`. By default the proxy tells the backend `none`. With `--chat-reasoning-effort` it sends the chat template's own `chat` value instead — check [Known Backend Limitations](#known-backend-limitations) before turning it on, because the backends tested reject it.

## Sampling Parameters

DeepSeek v4.1 Flash's recommended sampling values are `temperature` 1.0 and `top_p` 1.0 — the same in every reasoning mode, thinking and instruct alike. That is why the proxy applies them to every virtual model on Chat Completions and Responses.

| `--enforce-sampling-params` | Behaviour |
|----------------------------|-----------|
| `false` (default) | set `temperature` and `top_p` to 1.0 only when the client omitted them |
| `true` | always set both to 1.0, overriding any value the client sent |

No other sampling member is added or changed.

## Reading the Reasoning Text

On Chat Completions, a non-empty reasoning reported by the backend is returned in **both** `reasoning_content` and `reasoning` — in the message of a normal response and in every streamed chunk — so a client finds it whichever field it reads. When the backend reports no reasoning at all, neither member is present, so nothing renders an empty thinking block. The proxy never invents a reasoning it did not receive.

On a Chat Completions request (and a messages-form `/tokenize` request), the `reasoning_content` you send back as part of the conversation history is mirrored into `reasoning` the same way — and the other way round — so a backend that renders one of the two still sees the thinking history.

On `/v1/responses`, the proxy changes the model name and nothing else in the reply: the reasoning payload comes back exactly as the backend sent it.

## Model Name in Responses

Whatever the backend calls its model, you always see the virtual model name you asked for — in a normal response, in every chunk of a stream, and in `response.model` of a Responses stream. That is the virtual models' doing: a request naming another backend model comes back as the backend sent it, its own model name included ([Other Backend Models](#other-backend-models)).

## `/v1/models`

The models your backend serves, with the proxy's own among them: the backend's list is kept as it is, and the one entry the proxy replaces is the served model's, which gives way in its own place to one entry per virtual model. So `data` holds every other model the backend lists, unchanged and in the same order, with the virtual models where the served one stood; `models` mirrors `data` when the backend sent one; and every other top-level member the backend sent is kept as it was. An entry of the served model found more than once is replaced every time.

Each virtual entry carries the served model's own metadata and, when the backend publishes reasoning support for it, an adapted `reasoning` block: the base model advertises reasoning off as `none` and then the whole ladder, with `medium` as the default, and when `--enable-extended-models` is on, `<prefix>-instruct` advertises no reasoning and each `<prefix>-thinking-<level>` advertises only its own level as the default.

A backend that does not list the served model has no entry to clone the virtual models from: its list is relayed unchanged, with no virtual model added and no error in its place. A backend 2xx body that is not a JSON object is answered with HTTP 500, and a body with no reference list — no `models` or `data` array, or an empty one — is relayed unchanged. This list is one of the bodies the proxy reads into memory, so a body over the 100 MiB cap is answered with HTTP 502 ([Known Backend Limitations](#known-backend-limitations)).

## Token Counting

`POST /tokenize` forwards to the backend's tokenizer with the same prompt a chat request would build, so on a backend whose `/tokenize` applies the chat template its count matches `usage.prompt_tokens`. A body naming a virtual model with a `messages` array gets the same model, effort and reasoning treatment as a chat request; any other body (a raw `prompt` or `content`) only gets the model name. A `model` member that is absent or empty is filled in with the served model, and one naming another backend model is forwarded unchanged ([Other Backend Models](#other-backend-models)). Messages and tools must be in Chat Completions API format.

## OpenAI SDK Examples

### Base model (the client controls the reasoning effort)

Pick the base model and, if you want, a reasoning effort:

```python
completion = client.chat.completions.create(
    model="deepseek41f",
    messages=messages,
    reasoning_effort="high",   # a "high" level of reasoning
    stream=True,
    stream_options={"include_usage": True},
)
```

Omit `reasoning_effort` for the midpoint (`50`). Send `reasoning_effort="none"` for a non-reasoning answer, or a whole number as a string (`"35"`) to reach any point between the ladder levels.

### Preset model (the effort is chosen by the model name)

For a background or secondary client that cannot send a reasoning effort at all — an editor's fast model for conversation titles or commit messages, a memory backend making calls of its own — enable `--enable-extended-models` and name the model instead. Any value the client sends is ignored:

```python
completion = client.chat.completions.create(
    model="deepseek41f-thinking-medium",   # medium reasoning, automatically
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
    reasoning={"effort": "low"},
)
```

Other members of the `reasoning` object are preserved. See [Known Backend Limitations](#known-backend-limitations) before relying on this endpoint with a vLLM 0.35 backend.

### Reading the reasoning text

```python
message = completion.choices[0].message
thinking = message.reasoning_content or message.reasoning
```

## Health Check

- **`GET /health`**: returns `{"status":"healthy"}`, for Docker health checks and probes

## Log Levels

| Level | Description |
|-------|-------------|
| `COMPLETE` | Most verbose - includes the original request, the rewritten request and the response bodies, up to 64 KiB each |
| `DEBUG` | Debug information including parameter application details |
| `INFO` | General operational information, and the request log: each request's method, host, URI, client address and headers as it arrives, then its response status and time once handled. `GET` and `HEAD` requests to `/health` are answered by the proxy itself and never logged; every other request that reaches the proxy's routes is logged at `INFO`, and a `/health` request with any other method is handled and forwarded like any other path |
| `WARN` | Warning messages, and the requests the proxy refuses because the client sent them wrong (the served model name, a model name that is missing, empty or not a string, a `chat_template_kwargs` or an effort it cannot read, a body it cannot read or parse) |
| `ERROR` | Error messages only |

⚠️ **Privacy Warning**: LLM requests often contain sensitive or personal data (conversation history, personal information, confidential content). Every request that reaches the proxy's routes is logged at `INFO` with its headers except `GET` and `HEAD` requests to `/health`, which the proxy answers itself and never logs; a `/health` request with any other method is logged and forwarded like any other path. The values of `Authorization`, `Proxy-Authorization`, `Cookie`, `X-Api-Key` and `Api-Key` are replaced with `<redacted>` before they are written. Those five are the only ones redacted: every other header value is logged as it came, so a client that carries a secret in a header of its own (`X-My-Token`, say) writes it into the log in plaintext. The `COMPLETE` log level goes further and dumps the original request, the rewritten request and the response bodies in plaintext, up to 64 KiB each — the original and the rewritten body being the same one when the proxy left the request alone. A body over that cap is not logged: the log says it was skipped, with the size where one is known. The proxy warns at startup whenever `COMPLETE` is the level in force, however the level is spelled, saying that request header values outside the sanitized list and those bodies are logged. Only enable it in secure, non-production environments or ensure logs are properly secured and retained temporarily.

## Graceful Shutdown

The server supports graceful shutdown with a 3-minute timeout to allow in-flight requests to complete. Send `SIGINT` or `SIGTERM` to initiate shutdown: the listening address closes at once, so no new request is accepted, and the requests already in flight get up to 3 minutes to end before the remaining connections are closed.

When running under systemd, the proxy tells the service manager it is stopping before it drains, and the unit's `TimeoutStopSec` must cover the grace period: set it to at least 180 seconds. The systemd default of 90 seconds is shorter than the 3-minute grace, and systemd would kill the proxy in the middle of the drain.

Docker is shorter still: `docker stop` waits 10 seconds before it kills the container, so give it the time the drain needs — `docker stop -t 180`, `--stop-timeout 180` on `docker run`, or `stop_grace_period: 3m` in a Compose file ([Docker](#docker)). A second `SIGINT` or `SIGTERM` ends the drain at once, so a stop that proves too short can be sent again.

## Known Backend Limitations

These are properties of the backends the proxy forwards to, not of the proxy: the proxy relays what they answer. The proxy's own transport limits, which a backend has to work within, close the list.

- **`/v1/completions` is raw continuation on both backends.** There is no chat template and no reasoning channel: no think-tag delimiters, no reasoning member in the response, no reasoning breakdown in `usage`. Effort values such as `none`, `50` or a bogus one all return HTTP 200 with an unchanged envelope. Output may ramble, repeat or even be empty. Prompt arrays are accepted by vLLM and rejected by Basalt with HTTP 400.
- **vLLM 0.35 rejects the numeric effort values on `/v1/responses` with HTTP 400.** That schema only accepts the seven names `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, so the numbers the proxy sends for the ladder levels — and any client integer effort — fail validation there. On that build `/v1/responses` answers HTTP 400 unless reasoning is off: only the off value `none` passes (`chat` is rejected too). The proxy keeps sending the numbers, so the endpoint works unchanged on a backend that accepts them. Basalt's `/v1/responses` accepts the whole ladder.
- **The `chat` off value is rejected by both backends.** With `--chat-reasoning-effort` on, the value every endpoint tested refuses comes back as HTTP 400 (and HTTP 500 in one vLLM case). Leave the option off unless your backend accepts the chat template's own value.
- **On Basalt, `/tokenize` is a raw-string tokenizer only.** It takes `{"content": "..."}` and has no message support, so a messages-form `/tokenize` request gets the backend's HTTP 400. Basalt offers no chat-prompt token counting there either: its `/v1/messages/count_tokens` ignores effort and reasoning members, and its `input_tokens` does not match the mode-dependent chat `prompt_tokens`.
- **On vLLM, `/tokenize` parity with chat `usage.prompt_tokens` is not guaranteed.** It holds for the payloads measured (default, reasoning off, a low effort, an explicit numeric effort) but not for arbitrary messages, templates or other vLLM versions. Assistant reasoning is not rendered by that endpoint.
- **Session affinity is the backend's business.** The proxy guarantees no session affinity of its own and forwards your headers (the hop-by-hop headers, `Accept-Encoding` and `Host` aside, on every route) and unknown body members untouched; whether a backend binds a request to a session is up to that backend.
- **Transport and stream limits.** There are no global request or response timeouts — a client disconnect cancels the request upstream. The server bounds how long a client may take to send the headers of a request (10 seconds) and how long an idle connection is kept (120 seconds); reading a request and writing a response are unbounded. Request bodies on the four JSON POST routes (`/v1/chat/completions`, `/v1/responses`, `/v1/completions`, `/tokenize`) are capped at 100 MiB (HTTP 413 beyond that); `/v1/models` and the catch-all path apply no body limit. A request body that ends before the length it declared, or that cannot be read at all, is answered with HTTP 400 and never reaches the backend. A single streamed SSE event is capped at 10 MiB on a stream the proxy rewrites; a stream it relays as it arrives — the answer to a request naming another backend model, or a catch-all answer — carries no event cap. A backend may end an SSE event with a blank line of LF or of CRLF; the terminator it used is preserved as the proxy relays the event. A streaming response that fails after its headers were sent ends at the point of failure: the proxy adds no error status or body and cuts the connection, so the client sees a truncated stream rather than a complete one, and the answer to a request naming another backend model is relayed that way too, whatever its content type and whether or not it is an event stream.
- **Backend response size cap.** The backend bodies the proxy reads into memory — a non-streaming completion answer or error, a `/tokenize` answer and a `GET /v1/models` list — are capped at 100 MiB. A larger one is answered with HTTP 502 and the proxy's own JSON error, with no part of the backend's body forwarded. The answer to a request naming another backend model, passthrough answers and SSE streams are not read into memory: they are relayed as they arrive, so this 100 MiB cap does not apply to them — the 10 MiB per-event cap on a stream the proxy rewrites still does.
- **Encoding between the proxy and the backend.** Every request the proxy makes to the backend asks for its answer as it is — `Accept-Encoding: identity`, on the four JSON routes, `/tokenize`, `/v1/models` and the catch-all alike — replacing whatever encoding the client asked for, and the proxy compresses nothing itself. A client sending `Accept-Encoding: gzip` therefore receives the backend's uncompressed answer, which is a valid HTTP response. The backend must honour `identity`: the JSON bodies the proxy parses and rewrites are ones a compressed answer would not let it read. A passthrough answer, a raw `/tokenize` answer and the answer to a request naming another backend model are relayed byte for byte with the headers the backend sent, compressed or not.

## License

MIT License - see [LICENSE](LICENSE) file for details.
