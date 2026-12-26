# Running plugins

Plugins add behavior to Torana's built-in routing, local controls and optional
protocol bridges. Choose telemetry, tool policy, redaction or a transformation
that fits your workflow. No plugin is installed or enabled with the proxy.

This page is for operating them. If you want to *write* one, that lives with
the SDK: [torana-plugin-sdk](https://github.com/torana-edge/torana-plugin-sdk).
For repeatable local scenarios against a compiled bundle, see
[Testing a plugin](PLUGIN_TESTING.md).

The current host accepts ABI v1 plugins. The SDK repository supports ABI v1
guests in Go and Rust; Torana's example plugins use Go, while the Rust crate and
conformance guest demonstrate the same host boundary from a second language.

### Updating the host and SDK

The ABI major is v1. `abi_version()` also carries an exact contract revision;
the host checks that value and the exported function signatures at load time.
An SDK package version is separate from this revision. Helper fixes and docs
can keep the same contract, while a contract change requires rebuilding plugins.

When changing ABI contract revisions, rebuild every plugin with the SDK revision
used by the target Edge build, including all deployed bundles. Use
`torana plugin new` for a starter pinned to the host's SDK; existing projects
must update their Go module or Rust crate version and rebuild. Inspect each
rebuilt bundle and approve its new digest before routing traffic through the
new pipeline. Incompatible bundles are rejected during loading; they are not
partially interpreted. Keep the previous host and its approved bundles together
when preparing a rollback.

Plugin state is durable and stored transactionally in `plugin-state.db`. If the
database cannot be opened or validated, Torana refuses to start rather than
silently run stateful plugins without their safety history. Preserve the
database for diagnosis, repair or restore it from a known good copy, and then
start Torana again. Removing it deliberately resets plugin state; do that
only when losing that state is acceptable.

### Checking state usage

Open **Traffic → Plugin state** or run `torana stats | jq '.plugin_state'`.
The dashboard shows **Near limit** at 80% of either quota and **At limit**
when either is full. A plugin that needs to write new state can fail at
capacity. A plugin configured to block on failure may then stop the request.

- `total_bytes` counts key and value bytes across all plugins and reserved
  host data. Compare it with `max_total_bytes` (32 MiB by default). The
  database file also contains storage overhead. Each individual value has a
  separate `max_value_bytes` limit (256 KiB by default).
- `highest_key_count` is the largest current key count for any plugin.
  Compare it with `max_keys_per_plugin` (10,000 by default). If plugins hold
  keys, `plugin_with_most_keys` names one of them, breaking ties alphabetically.

The summary omits stored keys, values and host namespace names. Restarting
Torana retains this state. Review the plugin's retention behavior before
changing or removing any state.

## Installing

Examples use `torana` on PATH; use `./torana` from a source checkout.
For your first plugin, follow the [PII guard walkthrough](QUICKSTART.md#add-one-plugin).

You do not need to stop Torana. Run installation commands from another terminal;
the running process watches its plugin directory and discovers the new bundle
without a restart. Discovery does not approve, enable, or execute the plugin.
With the quickstart setup, run from the Torana checkout so installation targets
`./plugins`. For a different configured directory, pass its absolute path with
`--dir`; `TORANA_DATA_DIR` alone does not select the plugin directory.

```bash
torana plugin install https://github.com/you/your-plugins/tree/main/plugins/foo
torana plugin install github.com/you/your-plugins/plugins/foo # anyone's repo
torana plugin install github.com/you/your-plugins/plugins/foo@v1.2.0
torana plugin install https://gitlab.example.com/group/subgroup/repo.git//plugins/foo@v1.2.0
torana plugin install ./foo                                   # local directory
torana plugin list
torana plugin remove foo
```

Pasteable GitHub `.../tree/<ref>/<directory>` and GitLab
`.../-/tree/<ref>/<directory>` browser URLs are accepted directly. The shorter
`host/owner/repo/subdirectory@ref` form and the portable
`.git//subdirectory@ref` form remain supported. A ref may be a branch, tag, or
commit SHA. There is no privileged plugin channel: every plugin is installed
from an explicit source chosen by the operator.

For a private repository, clone it with your normal Git credentials, review it,
then pass the local plugin directory to `plugin install`. The command accepts
one or more source arguments; prefer explicit directory paths over a broad shell
glob, which may also expand to non-plugin files.

Plugins are **compiled locally from source**, never downloaded prebuilt. Nested
Go and Rust packages and embedded assets are supported; symlinks, special
files, and existing toolchain output are rejected or omitted during bounded
staging. You can
read what you are about to run, and the digest is computed from what your own
machine built. Go plugins require the local Go toolchain. Rust plugins require
Rust 1.85+, Cargo, `protoc`, and the `wasm32-wasip1` target:

```bash
rustup target add wasm32-wasip1
torana plugin build ./my-rust-plugin
# Review and keep my-rust-plugin/Cargo.lock generated by the build.
torana plugin install ./my-rust-plugin
```

`torana plugin new my-plugin --language rust` pins the same SDK release
as the Go scaffold. For SDK v0.7.2, Cargo fetches the exact
[release commit](https://github.com/torana-edge/torana-plugin-sdk/commit/c07c823029a5a7f8c07e330181c52a4f844f585e)
from GitHub and checks its package version. The initial crates.io upload
failed. Other versions use crates.io. Commit the `Cargo.lock` produced by
the first Cargo build. The host checks the ABI and requested capabilities
of existing plugins independently of the scaffold version.

Cargo may execute native `build.rs` programs while compiling—before a WASM
digest exists to approve. Torana therefore refuses one-step installation of a
remote Rust source. Clone it, review the crate and dependency/build-script
surface, and keep a reviewed `Cargo.lock`; installation builds with `--locked`.
Then install the local path. The build pins Cargo to the operator's
active Rust toolchain, so a source-tree `rust-toolchain` file cannot silently
select or download a different compiler. This is intentionally stricter than
the Go remote-source path, whose compiler does not execute package source while
building.

That digest is deliberately a **local approval identity**, not a published
cross-machine reproducibility claim. Official bundles are proven reproducible
across different staging paths with one toolchain, but Go patch versions may
produce different WASM bytes. Go installation sets `GOTOOLCHAIN=local` so source
cannot make your machine download and execute a different compiler before you
have approved anything. Allowing an automatic download to pin the compiler
would weaken that boundary; requiring every developer to preinstall one exact
patch would make installation brittle for a registry digest Torana does not
need. The registry therefore publishes source coordinates and permissions,
not a supposedly universal bundle digest. Two developers may approve different
local digests for the same source, and each approval still binds to the exact
bytes that developer runs.

## Approving

Installing does not enable anything. Torana loads no plugin you have not
approved, and it says so on startup if you have configured one you haven't:

```
plugin pipeline: enabled plugin "schema_translator" was not loaded —
no operator approval for digest sha256:574d412d…
```

For the simplest path, open the local control plane at `/_torana/`:

1. Select the installed plugin and review its requested permissions.
2. Configure required resource bindings and budgets. For `pii`, bind its
   scanner to a configured local provider; add a model override only when that
   provider requires it. `pii_guard` has no model or network resource.
3. Choose **Approve and enable** and confirm the review dialog. Torana applies
   the approval and pipeline change together.

Send another request and check the plugin's result. The
[per-plugin guides](https://github.com/torana-edge/torana-plugins#choose-a-plugin)
explain settings, resources, and expected output.

Prefer the CLI or an agent-driven workflow? Use the plugin's guide to prepare
the approval, then:

```bash
torana plugin inspect pii
# Review the digest and prepare approval.json using its guide.
torana plugin approve pii --file approval.json --yes
torana plugin enable pii --yes
torana plugin status
```

Permissions must equal the manifest's requested set. Bind every required
resource, narrowing budgets where appropriate. Use `plugin status` to confirm
what is loaded, not just installed.

**Approval binds to the digest.** Rebuild the plugin, change a permission, or add
an `agent.json`, and it must be approved again. That is the point: you approved
one exact artifact, not a name.

## What the sandbox does and does not protect

The sandbox is real. A plugin runs in `wazero` with no filesystem, no network,
and no environment. It sees the request as protobuf and nothing else. That is
what makes it reasonable to run a plugin someone else wrote.

Plugins may request narrowly declared private logical files. The operator sees
the path, operations, size, and rotation budget at approval; Torana chooses the
OS path, prevents cross-plugin access, and resolves it through `torana plugin
file path`. Read that path using your shell's `cat`, `tail`, or PowerShell
`Get-Content`. The approved budget may only narrow the manifest request. The host caps
each generation at 64 MiB, retained rotations at 15, and total private-file
storage for one plugin at 256 MiB. A plugin still cannot select an OS path or write the
operator audit sink.
The host records the
ordered names of plugins it actually invoked and any attributed verdict; see
[Structured audit log](AUDIT_LOG.md).

Capabilities are not a sandbox boundary on their own — a manifest is the
plugin's wishlist, and the boundary is *your* approval of a specific digest.
Read the requests before granting them, particularly `env.host_call.*`, which
reaches host functionality, and `env.serve_http`, which lets a plugin vend a
page inside the control plane.

### Capabilities worth pausing over

Some capabilities reach beyond observing or changing the current payload.
Review their data and spending boundaries before approving them.

| Capability | What it actually allows |
| --- | --- |
| `env.background_tick` | Runs plugin code on a timer with **no request in flight**. Everything else a plugin does appears in a trace of your own traffic; this does not. |
| `env.host_call.torana_send_request` | Lets the plugin **send its own provider requests**, which costs you money. It cannot choose a destination — only providers you configured — and never sees your credentials, but it can spend within the budget you set. |
| `env.shared_cache_get` / `env.shared_cache_set` | Crosses the normal plugin-private cache boundary. A granted plugin can read or replace keys intentionally published for other approved plugins. Ordinary `env.cache_*` never does this. |
| `env.state_set` / `env.state_get` | Durable, **plugin-private** key/value storage that survives restarts. A plugin may keep prompt fragments there. |
| `env.file_*` | Access only to manifest-declared logical files with operator-visible operations, size, and rotation bounds. No OS paths are visible to the guest. |
| `env.credential_get` | Resolves only operator-bound credential slots. The plugin declares the purpose but never sees provider configuration or other credential IDs. |
| `env.http_request` | Calls only operator-approved endpoint slots with exact origins, methods, timeouts, byte limits, rate limits, redirect blocking, and private-network protection. |
| `env.model_complete` | Sends bounded text completions through manifest-declared model-service slots. The operator chooses the provider, URL, model, credential, and budgets; the guest sees only the logical slot name. |
| `env.model_pricing` | Reads only operator-bound pricing resources by logical name. Pricing is plugin input, not a global Torana setting or a table supplied by the guest. |
| `env.route_request` | Lets the plugin choose a configured provider or model for the current request. Review its routing policy because that choice can change cost and response behavior. |
| `env.route_request.effort` | Separately permits the plugin to request an effort change along with a route. That can change cost and prompt-cache behavior; granting it does not override the harness's effort unless a plugin actually requests a change and the host supports it. |
| `env.suggest` | Lets the plugin propose a conversation-scoped action for you to review. A suggestion is not an automatic route or configuration change. |
| `env.model_capabilities` | Lets the plugin read only the model capabilities and pricing you explicitly declared in Torana's provider configuration. |

`env.model_complete` excludes cache-read tokens from `input_tokens`: the host
subtracts that known subset from OpenAI-compatible and Gemini totals, while
Anthropic already reports it separately. Cache-write counts are passed through
without assuming they overlap input totals. If a reported count is negative,
exceeds the result's `int32` range, or cached reads exceed an inclusive input
total, the completion is returned with usage absent. Cost-sensitive guests can
decline work with unknown cost without failing the hook; counts are never
clamped or guessed. The host applies the same validity check before charging
the hourly token budget, so an invalid report cannot exhaust it. These calls
still consume the per-minute call budget; later valid usage still charges the
token budget. Ordinary provider responses and the plugin-egress feed retain
their provider-native usage semantics on the wire. For intercepted responses,
the plugin-visible `response.usage.input_tokens` is the **total prompt input**,
including cache reads and writes when the provider reports them separately.
`cache_read_tokens` and `cache_write_tokens` are subsets of that total, not
extra tokens to add. This differs from the model-service completion usage
described above. Torana's dashboard continues to show provider-native counts.
Every model-service response is recorded in that feed before the guest decides
whether its content is useful, including empty completions.

The feed can therefore contain counts the host rejected. It has no usage
validity or presence flag: check `tokens_in`, `tokens_out`, `cache_read_tokens`,
and `cache_write_tokens` against the range and cache-read rules above, using the
provider format active when the call ran. All-zero counters cannot distinguish
missing usage from an explicit zero report. For workload-cost reconciliation,
treat invalid or unverifiable usage as unknown cost; an omitted token-budget
charge is not evidence that the provider billed nothing.

None of these does anything on its own. Ticks are off unless you set an
interval, egress is refused unless you set a budget, and both are refused
outright without the grant. But an approved plugin holding all three can work,
and spend, while you are not looking. Grant them to plugins whose source you have
read.

### Instance concurrency and idle memory

Each plugin may execute on up to four WASM instances concurrently by default.
Torana keeps one instance ready, grows lazily when concurrent requests need
more, and retires the burst-created idle instances after at least one quiet
minute. This preserves immediate low-traffic response while avoiding permanent
retention of a previous traffic spike.

The timeout is configurable, and an explicit zero disables retirement for an
operator who prefers to keep every burst-created instance warm:

```json
{ "plugins": { "runtime": { "instance_idle_timeout_seconds": 120 } } }
```

`pool_size` remains the concurrency ceiling, not a promise to preallocate or
permanently retain that many instances. Lowering it can reduce memory but also
limits parallel plugin execution; measure the workload before changing it. A
nonzero idle timeout must be between 10 seconds and 24 hours.

### Runtime settings

Pool size, idle retirement, ticks and plugin-egress budgets are startup settings.
The live CLI pipeline snapshot manages order, hook order, configuration and
approvals; it does not expose `plugins.runtime`.

Each plugin call has a 90-second deadline by default. That leaves room for
approved local-model calls, which execute inside the plugin call's outer
deadline. Override it when your model or latency budget needs a different
bound:

```json
{ "plugins": { "runtime": { "call_timeout_ms": 120000 } } }
```

This is a wall-clock limit for one plugin hook, not just its model request. A
smaller value can fail a model-backed plugin before its separately approved
model-service timeout expires.

For an existing instance, run `torana status` and note its managed configuration
path, then `torana stop --yes`. Edit the existing `plugins.runtime` object in
that file while the process is stopped, preserving all other settings and
secrets. Use the same data directory and run `torana start`, then
`torana status` to verify. On a fresh instance only, set these values in the
seed before the first start. Never edit managed files while Torana is running.

### Turning on background ticks

Ticks are off by default. A plugin that declares `run_on_tick` still does
nothing until you choose a cadence:

```json
{ "plugins": { "runtime": { "tick_interval_seconds": 60 } } }
```

The floor is 10 seconds. Every declaring plugin is woken on the same tick, so
this is a global cadence, not a per-plugin one; a plugin that wants to act less
often counts ticks itself.

### Budgeting plugin egress

A plugin that can send provider requests still cannot send any until you say how
much it may spend:

```json
{
  "plugins": {
    "runtime": {
      "egress": {
        "cache_warmer": { "max_calls_per_minute": 4, "max_tokens_per_hour": 200000 }
      }
    }
  }
}
```

Budgets are per plugin and roll over a window, so a throttled plugin recovers
rather than being locked out. `max_calls_per_minute` is the hard ceiling.
`max_tokens_per_hour` is a backstop for calls that are individually cheap but
collectively large; it is checked against tokens already spent, since a call's
cost is not knowable before making it, so it can overshoot by one call.

To preserve that bound, token-budgeted calls for the same plugin/resource are
serialized through provider completion and accounting. Waiting consumes the
caller's timeout and is cancellable; a canceled wait consumes no call slot.
Different resource keys can proceed independently. Concurrent reservations
would require a defensible per-call token upper bound, which this API does not
currently provide; enabling parallelism by simply dropping the lock would
weaken the spending guarantee.

Every plugin-originated request appears in the live feed marked
`plugin-egress` and attributed to the plugin, and `/stats` counts calls and
refusals per plugin. If a plugin is spending, you can see it.

### Binding model services and pricing

A plugin that needs a model declares a stable purpose such as `scanner` or
`summarizer`; it does not name a vendor. During approval, bind that slot to one
configured provider, then choose limits no larger than the manifest requested.
Model and path normally come from the provider's defaults and API format; a
binding may override either in Advanced settings. Single-model local endpoints
can omit a model when their API allows it. The same plugin may declare
multiple independent slots without learning any provider URL or credential.

Pricing works the same way. A plugin declares a purpose such as `target`; the
operator supplies the provider/model coordinates and their explicit rates.
When a pricing resource is attached to a model-service slot, its single model
must match that service. Missing bindings fail closed, and changing the bundle
requires approval again.

The control plane derives plugin configuration forms from `schema.json` rather
than plugin-specific UI code. Scalar JSON Schema properties render as ordinary
controls. Add `"x-torana-advanced": true` to tuning fields that should stay
out of the first-run path; they appear inside the generic Advanced settings
disclosure. The raw JSON editor remains available for arrays and nested shapes.

### Plugin telemetry limits

Plugin-defined counter, metric, and label names use the ASCII grammar
`[A-Za-z0-9][A-Za-z0-9._-]{0,63}`. Each plugin may retain at most 64 `/stats`
counter names and 64 OTel metric names; each OTel metric may retain at most 64
distinct label sets, with at most eight labels per set. Label values must be
valid UTF-8 and at most 128 bytes. The `plugin` label and host-owned Torana
instrument names are reserved, so a guest cannot spoof attribution or collide
with platform telemetry.

These are lifetime bounds, not rolling caches: allowing entries to churn would
still create unbounded OTel aggregations. A rejected `/stats` update increments
that plugin's fixed `_rejected_updates` counter. A rejected OTel update
increments `torana_plugin_metric_rejections_total{plugin,reason}`. Guest-chosen
names or values are never copied into those overflow signals.

## Ordering

The pipeline runs approved plugins in the configured order. Plugin-specific
ordering, compatibility and conflicts belong in the
[individual setup guides](https://github.com/torana-edge/torana-plugins#choose-a-plugin).

Review the suggested order in each plugin's guide; not every semantic
dependency can be inferred by the host. Manifests can declare `requires_upstream`
plugin IDs; Torana refuses startup when an approved dependent appears without
its approved dependency earlier in `plugins.order`. `torana plugin list` shows
what is installed; the control plane shows what is actually live.

Manifests can also declare `conflicts_with` stable plugin IDs. If either exact
approved bundle names the other, they cannot run in the same pipeline
generation; order does not resolve the conflict. Unapproved or otherwise
skipped bundles do not block an approved plugin from running.

`plugins.order` remains authoritative for loading, lifecycle, and the default
execution order. A plugin cannot assign itself priority. When an operator needs
different observation policy for a particular multi-plugin hook, use an exact
`plugins.hook_order` override:

```json
{
  "plugins": {
    "order": ["audit", "policy", "observer"],
    "hook_order": {
      "run_after_response": ["policy", "observer", "audit"]
    }
  }
}
```

An override must list every plugin named in `plugins.order` that declares that
hook exactly once, even while a bundle awaits approval; skipped plugins simply
do not appear in that immutable live generation and the remaining relative
order is preserved.
Missing, extra, duplicate, disabled, or wrong-hook names fail the configuration
instead of being appended implicitly. Supported keys are
`run_before_request`, `run_after_response`, `run_on_stream_chunk`, and
`run_on_tick`; `run_on_http_request` is target-addressed and cannot be ordered.
Declared upstream dependencies and the route-before-compaction economic rule
still apply to the effective hook order. A hot reload builds immutable hook
orders with the new plugin generation and swaps them atomically, so an
in-flight request never observes half an order change.

Plugins may declare optional `minimum_torana_version` and
`maximum_torana_version` bounds. A tagged host with a semantic version enforces
them. Development and commit-SHA builds have no reliable product version, so
they log and skip this product-version gate while still enforcing
`abi_version`, hooks, permissions, exports, and approvals.

## Failure policy

Each plugin declares `pass` or `block`, and you confirm it at approval time.

`pass` means a failing plugin is skipped and the request proceeds. Right for
telemetry or compaction: degraded is better than broken.

`block` means a failing plugin rejects the request. Right for anything
security-shaped — a PII scanner that fails open is worse than no PII scanner.

One guest invocation is bounded by a five-second host timeout. A timeout or
trap follows that plugin's approved `pass`/`block` policy; it is not retried.
Before-request hooks delay the provider request, and stream/after-stream hooks
delay completion of the client response because Torana must keep request state
alive until the stream pipeline finishes. In other words, observational stream
plugins are still on the client's critical path. If Torana itself is down, the
client sees an ordinary connection failure unless the client has a separately
configured direct-provider fallback; Torana does not silently bypass itself.

## Format-specific provider extensions

Each format has a documented per-format envelope grammar for its
provider-visible unparsed fields. The Gemini/Code Assist two-scope
envelope (outer-wrapper extras + the structural `request` member holding
inner-request extras, with the canonical members FORBIDDEN as extras and
rebuilt from the canonical ABI fields) is specified in
`GEMINI_ANTIGRAVITY.md`; replacements that smuggle canonical members
through the extras path are plugin-output invalidity (`pass` rolls back,
`block` refuses). The host-only topology facts (format variant, Code
Assist flag, Responses layout) are typed and never part of the ABI.
