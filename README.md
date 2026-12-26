# <img src="./assets/logo/torana-color.svg" width="40" align="absmiddle" /> Torana Edge

**Your coding agent. Now programmable.**

Use sandboxed plugins to rewrite model requests, switch models, and transform
response streams across [supported coding agents and APIs](docs/HARNESS_COMPATIBILITY.md).
Torana runs locally and needs no Torana account.

[![Release](https://img.shields.io/github/v/release/torana-edge/torana-edge)](https://github.com/torana-edge/torana-edge/releases/latest)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Works with Claude Code, Codex HTTP, and the Gemini API](https://img.shields.io/badge/works%20with-Claude%20Code%20%C2%B7%20Codex%20HTTP%20%C2%B7%20Gemini%20API-2dd4bf)](docs/HARNESS_COMPATIBILITY.md)

[Get started](docs/QUICKSTART.md) · [Browse plugins](https://torana.sh/plugins/) ·
[How it works](https://torana.sh/how-it-works/) · [Documentation](docs/README.md)

<p align="center">
  <img alt="Torana sits between your coding tools (Claude Code, Codex, OpenCode, Pi or your own agent) and model providers (Anthropic, OpenAI, DeepSeek or your own model), with WASM plugins, a Go/Rust SDK, an MCP server, a CLI and a web UI" src="https://torana.sh/readme/torana-overview.gif" width="480">
</p>

## What you can do

| You want to | For example | Use |
|---|---|---|
| See where your tokens go | Inspect the input, output, and cache usage your provider reports for requests routed through Torana | Live Feed, `torana stats`, [`usage_logger`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/usage_logger/README.md) |
| Check new tool output for secrets | When a tool returns a recognized API key, replace the flagged result with a tool error before sending the request to the primary model | [`pii_guard`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/pii_guard/README.md) (patterns, no model) or [`pii`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/pii/README.md) (sends eligible text to your chosen scanner) |
| Limit the tools the model sees | Expose search and read tools, omit deployment tools during a review | [`tool_governor`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/tool_governor/README.md) |
| Connect different APIs | Send Anthropic-format requests to a local OpenAI-compatible model server | [Protocol bridges](docs/PROTOCOL_BRIDGES.md), no plugin needed |
| Trim old tool output | Shorten repeatable search results with rules, or apply a model summary when estimated savings cover cache rewrites and summarization | [`keyword_compactor`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/keyword_compactor/README.md) or [`compactor`](https://github.com/torana-edge/torana-plugins/blob/main/plugins/compactor/README.md) |
| Add your own rule | A sandboxed Go or Rust plugin that runs only after you approve its permissions | [Plugin SDK](https://github.com/torana-edge/torana-plugin-sdk) |

[Try a fake key and a narrower read](#add-one-plugin) with your existing
agent and provider. The same rule works across routed agents.

## Quick start

Install Torana on macOS or Linux. The default installer adds `~/.local/bin`
to your shell profile if needed; use `sh -s -- --no-modify-path` to skip:

```bash
curl -fsSL https://torana.sh/install.sh | sh
```

<details>
<summary>Windows (PowerShell)</summary>

Adds Torana to your user PATH. Pass `-NoModifyPath` to the installer to skip.

```powershell
$installer = Join-Path $env:TEMP ("torana-install-" + [guid]::NewGuid() + ".ps1")
Invoke-WebRequest https://torana.sh/install.ps1 -OutFile $installer
& $installer
Remove-Item -LiteralPath $installer
```

</details>

The installer selects your OS and CPU architecture and verifies the release's
SHA-256 checksum. It does not start Torana. Follow its PATH guidance for your
current terminal; future terminals pick up the saved PATH automatically.
[Inspect the installers](https://github.com/torana-edge/torana-edge/tree/main/scripts)
or [download a binary directly](https://github.com/torana-edge/torana-edge/releases/latest).
No Git or Go is needed to run the proxy. To build it yourself, see
[Contributing](CONTRIBUTING.md#getting-a-build).
The [full quickstart](docs/QUICKSTART.md) includes a first request and harness setup.

Start on a free local port:

```bash
torana start --port 8143
torana status
```

Torana creates its managed configuration automatically. You do not need a
checkout, a seed file, or `TORANA_DATA_DIR` for this walkthrough.
Use any free port. The CLI discovers the running instance, so later commands
and harness setup do not need to repeat it. This guide uses `8143` so the
startup choice is explicit instead of assuming a common local port is free.

### Use the harness you already have

Which coding harness do you use? Keep your existing provider and login. Pick
the [setup recipe for your harness](docs/HARNESS_SETUP.md)—including Claude Code,
Codex, Antigravity, pi, and oh-my-pi.

For an already signed-in Claude Code session, launch it through the default
Anthropic route:

```bash
ANTHROPIC_BASE_URL="$(torana endpoint anthropic)" claude
```

Ask it to read a small, non-sensitive file, then find the request in Torana's
**Live Feed**. The [Claude setup notes](docs/HARNESS_SETUP.md#claude-code) explain how
existing API-key or token settings can take precedence over your login. Your
provider's normal billing and usage limits still apply.

Prefer a direct API request? The [optional API-key example](docs/QUICKSTART.md#optional-use-an-api-key-directly)
uses DeepSeek and explains what to change for your own provider. For a local
model server, follow [Local models](docs/LOCAL_MODELS.md).

Open the running instance's local UI, or keep using the CLI:

```bash
torana open
torana feed --follow
torana stats
torana plugin status
```

`feed --follow` streams new request metadata like `tail -f`. Plain `feed`
prints the latest in-memory snapshot (up to 200 events). Torana does not keep a
full prompt/response traffic log, and the recent feed resets when it restarts.

`start`, `status`, and `stop` print readable summaries; add `--json` when
driving them from scripts or an agent.
`endpoint` prints the running origin, or a provider route such as
`torana endpoint anthropic`, for shell and harness configuration.

## Add one plugin

Install maintained plugins by name—no Git or Go needed. Torana verifies the
release bundle against its checksums and independently published catalogue
digest. You review its permissions before enabling it.

Name-based installs require Torana 0.1.1 or newer. Already on 0.1.0?
Re-run the installer above to upgrade.

Try `pii_guard` with your existing provider. It checks new tool results for
recognizable secrets without calling another model or service.

```bash
torana plugin install pii_guard
torana open
```

In **Pipeline**, select **pii_guard**, review the digest and permissions to
replace tool results and remember decisions, then choose **Approve & enable**.
In a fresh test directory, create `demo.txt` yourself with these two lines.
Use only this fake value and keep it out of the prompt.

```text
ENVIRONMENT=staging
PAYMENT_API_KEY=sk_test_torana_demo_not_a_real_key_123
```

1. Ask your routed agent to read the whole file once and stop if withheld.
   In **Live Feed**, look for `transform` and `pii_guard` on the follow-up
   request. The provider receives a tool error in place of the flagged result.
2. Ask it to run `head -n 1 demo.txt` (PowerShell: `Get-Content demo.txt -TotalCount 1`).
   It should now see `ENVIRONMENT=staging`. A replay of the earlier result
   may still cause a transform on the same request.
3. Connect a [second agent](docs/HARNESS_SETUP.md) to this Torana instance
   and repeat in a new session. Leave the plugin configuration alone.

Your agent can still read files locally. This check covers selected patterns
in tool results. Prompts, arguments and unexamined history can still reach
the provider. See the [quickstart](docs/QUICKSTART.md#add-one-plugin)
for limits, usage logging and optional model-based checks.

The [plugin listings](https://torana.sh/plugins/) include tool policy, telemetry,
PII checks, schema adaptation and optional compaction. Compaction is a plugin
use case, not a promise of savings:
[read the measured results](https://github.com/torana-edge/torana-plugins/blob/main/plugins/compactor/DEEPSEEK_RESULTS.md).

## Every step you can hook

Plugins process supported HTTP inference requests and responses, including
server-sent events. For [Codex](docs/HARNESS_SETUP.md#codex), use HTTP/SSE
with WebSockets disabled. Plugins don't intercept local file access, shell
commands or your harness's own permission prompts.

| Step | What a plugin can do |
|---|---|
| Before the request leaves | Rewrite messages and system prompts, add, remove or replace tools, edit tool results, set cache markers, route to a different model or provider, or block the request |
| While it streams back | Transform streamed tokens and tool-call deltas |
| After the response | Record the response, usage and cost, or suggest a model switch |
| Between requests | Run background work such as cache warming |
| From the agent itself | Expose plugin tools your agent can call over MCP |

Built-in [protocol bridges](docs/PROTOCOL_BRIDGES.md) also connect Anthropic, OpenAI and Gemini APIs.

### What that gives you

- **See your traffic.** Inspect requests, usage and plugin activity from the
  terminal or the local Web UI.
- **Make your own rules.** Install community source or write a Go/Rust WASM
  plugin for tool policy, metrics, redaction or a workflow-specific transformation.
- **Reuse your plugins.** Plugins work on one shared request/response format
  across supported OpenAI, Anthropic and Gemini APIs.
- **Connect different APIs.** Optional [protocol bridges](docs/PROTOCOL_BRIDGES.md)
  translate supported features between a client and a backend. No plugin needed.
- **Stay in control.** Choose each plugin, inspect its exact build, and approve
  its permissions and resource budgets before enabling it.

Torana runs on your machine, with no Torana account or hosted control service.
Requests still go to the model endpoint you configure. Approved plugins can
also use explicitly bound model services or HTTP endpoints; local-first does
not mean every configured destination is local.

## Configuration

On first start, Torana imports `config.json` into its managed store at
`$TORANA_DATA_DIR/config.json` (or the platform's user-config directory when
that variable is unset). Change a running instance through the CLI or UI,
not by editing the original seed:

```bash
torana config get > settings.json
# Edit the "config" object, preserving "revision".
torana config apply --file settings.json --yes
```

The host validates changes and rejects stale snapshots. Plugin configuration
and order have [separate pipeline commands](docs/CLI.md#plugin-configuration-and-pipeline-order).
[Credential changes](docs/CREDENTIALS.md) require stopping the instance before
writing its on-disk credential store.

For startup overrides and telemetry settings, see the complete
[environment-variable reference](docs/CLI.md#environment-variables).

## How routing works

A request to `/provider/<name>/<path>` selects a configured backend.
Recognized inference endpoints enter the plugin pipeline; each plugin receives
the shared format rather than vendor-specific JSON. Approved changes are
validated by the host before traffic continues.

Native routes pass auxiliary endpoints through as ordinary HTTP. Routes with
an explicit bridge reject auxiliary endpoints with HTTP 400, including
same-contract bridges. See the [compatibility guide](docs/HARNESS_COMPATIBILITY.md)
and [bridge reference](docs/PROTOCOL_BRIDGES.md) for supported features.

For clients without a usable base-URL override, an optional
[TLS-intercepting ingress](docs/GEMINI_ANTIGRAVITY.md) is available. It is off
unless configured and trusted by the client.

When finished, run `torana stop --yes`. Restore your harness's original
provider/base URL before using it without Torana.

## Build with us

Try Torana with a request you already make. Hack together a small plugin,
or move a harness-specific tool policy into one you can reuse.

[Plugin SDK](https://github.com/torana-edge/torana-plugin-sdk) ·
[Plugin examples](https://github.com/torana-edge/torana-plugins) ·
[Contributing](CONTRIBUTING.md) · [Report an issue](https://github.com/torana-edge/torana-edge/issues)

For evaluation, see the [public performance reports](benchmarks/README.md):
both proxy-only overhead and plugin-chain CPU/memory costs are documented.
For deeper operation and development topics, use the [docs index](docs/README.md).

If Torana is useful to you, a ⭐ helps others find it.
