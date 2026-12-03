# codemowers/agent: GitOps agent harness

This is the implementation contract. Keep it current when behavior or architecture
changes; README.md covers setup and operation.

The harness is Kubernetes-native. Its safety boundaries are confinement, scoped
credentials, authenticated inputs and human review. Docker/Compose runtime
deployments are outside scope. Skaffold builds the harness images in cluster
Kaniko Pods; workers build application images through the harness build
service, which invokes Skaffold's cluster Kaniko workflow in a shared builds
namespace. Namespace administrators provision it separately; the harness chart
does not own its lifecycle.

## Repository conventions

- Make breaking changes directly; do not add migration or compatibility paths.
- Use single quotes for JavaScript strings and template literals for interpolation.
  JSON, selectors and CLI configuration are data.
- Keep dependency/toolchain Docker stages independent of application source stages.
  Pin dependencies and tools; prune Node production dependencies. Keep credentials,
  local configuration, editor files and generated build output out of Git and image
  contexts. Generated CRDs and DeepCopy methods are the exception.
- `operator/api/v1alpha1` is the API source of truth. Express schemas, validation,
  defaults, bounds, CEL, scope, subresources and printer columns as kubebuilder
  markers. Run `go generate ./api/...` from `operator/`; never edit `chart/crds/`
  or `zz_generated.deepcopy.go` by hand. Every bound must admit the operator's
  own status writes. CI checks generated output.
- Keep CSS organized by component and one block per responsive breakpoint. Remove
  superseded rules. Preserve desktop, mobile drawer, composer and read-only layouts.
- Run focused verification, then the relevant integration checks. Do not add tests
  that merely repeat implementation details or rerun broad checks without a new
  change or unresolved concern.
- Preserve existing PVCs and their contents during cleanup. No automation receives
  RBAC to create or edit Agents. Namespace administrators select their specs,
  credential Secret and ServiceAccount; those choices are trusted configuration.
- Product drafts describe the application, requirements and acceptance criteria.
  Platform recipes belong in live MCP guidance and worker rules. Preserve each
  product's ownership, storage and recovery requirements. Drafts may tell the
  worker to respect Test, Build and Deploy controls; `Task.spec.controls` lists
  the controls that are on, the dashboard toggles them, and `get_task` (own Task
  when unnamed) returns the current list.

## Infrastructure discovery

Use the configured Codemowers MCP for global engineering guidance and the target
cluster's Driftmower MCP for identity, capabilities, inventory, admission, schemas,
access, logs and metrics. First read the Codemowers index, then applicable sections.
Before infrastructure recommendations or actions, including container smoke tests,
read deploying/discovery and deploying/general and query cluster identity,
provisioning capabilities and namespace readiness. Verify the MCP cluster's API
URL against the explicit kubeconfig context. Deployment-specific MCP URLs belong
in the separately provisioned ConfigMap, not repository configuration.

The generic Driftmower alias may point elsewhere. When native tools are absent,
use the authenticated MCP transport with its scoped ServiceAccount flow. Inspect
`structuredContent` and warnings; text may be only a summary. Before drafting
platform manifests inspect relevant CRD schemas, policies and bindings, and exact
operation access. A schema does not establish write permission. Discover hostname
conventions from policy; do not guess suffixes from existing Ingresses.

Use bounded `query_logs` calls with exact Pod/container names before `kubectl logs`.
An empty query is not proof of success or missing Kubernetes logs. A bounded
kubectl fallback needs an unavailable capability or an evidenced missing/denied
result; state the reason. Never exec into Pods for diagnostics. Do not expand RBAC
to silence warnings. Use kubectl/Skaffold to apply and wait when MCP lacks a matching
operation. Reuse discovery within a turn instead of repeatedly scanning everything.
Failed or unclear infrastructure is a blocker: report the exact error and stop.
Do not switch builders, registries, namespaces, privileges or mounts to work around
it. Never change repository visibility or publish to a personal registry to get a
build through. Forward credentials only to their configured, verified service.

## Runtime

All Go programs share the `operator` module. There are three images:

| Image | Contents |
| --- | --- |
| `agent` | Scratch image with operator, webhook, feeds, device bridge, worker and builder binaries |
| `agent-runner` | Ubuntu toolchain plus the Go worker and build service |
| `agent-mailbox` | Node IMAP, SMTP, archive/list services and Mailbox MCP |

The operator serves OIDC SPA/API, execution-bound Agent MCP and authenticated
HTTP event intake. Controllers hold the `agent-operator.codemowers.ai` Lease;
API/MCP/intake serve on every replica. There is no broker, resident worker,
idle timer, CLI backend, CLI session epoch, worker version or configuration hash.

An Agent owns namespaced Tasks. Directly declared Tasks have immutable
`spec.agentRef`; the operator establishes the matching ownerReference and label
before creating resources. Workers cannot write Agent or Task Kubernetes resources.
The operator's only Agent spec write is `spec.suspend`, for a dashboard caller with
`suspend`; the chart admission policy rejects its other Agent mutations.

A Task runs one worker Pod per turn, on the same workspace PVCs:

- `worker`: Go Messages API loop and local subprocess tools. PID 1 reaps orphaned
  children, checkpoints messages before model calls/tool execution and exits after
  the turn. Stop deletes the Pod; SIGTERM preserves available state/result, with
  the bounded termination message as a reporting fallback.
- Pod defaults disable API token automount, retain `hostUsers: false` and
  `restartPolicy: Never`. Harness/example workers run as UID/GID 1000, non-root,
  without privilege escalation or Linux capabilities. Platform admission must
  enforce user namespaces or a supported Kata runtime and reject confinement/host
  access bypasses. Neither Kata nor local models remove API privileges.
- The worker mounts the Agent ServiceAccount token; its RBAC is the only API
  boundary, so grant each Agent only what its shell may do. Pat's ServiceAccount
  has no grants; krtek is cluster-admin. Operational reads use Driftmower and
  builds/deploys use the build tool. Repository files remain untrusted input.

Worker Pod names contain the Agent resource prefix, a stable Task UID-derived
stem and a random incarnation. Workspace PVC names contain the Agent prefix,
volume name and Task UID prefix. Names in `status.workspacePVCs` are retained.
A same-name PVC with another owner is an error. Deleting a Task deletes resources
owned by it; stopping/suspending preserves its PVC and external deployments.

`Task.status` holds bounded pending chat inputs, source-key wake timestamps,
phase/reason, current Pod pointers, last activity/event-turn time, last turn
summary/metrics, last build summary, MCP states, completion and references. It
holds no conversation, tool results, event bodies or streamed text. The latest
prompt, wake or result orders the Task list; lifecycle updates do not reorder it.

A new Task receives its objective once. Pending chat starts a turn immediately.
Event-only turns wait until `coalesceSeconds` since the previous event-started
turn (Task override, Agent default, then 180 seconds; zero disables the delay).
Suspended Agents/Tasks still accumulate inputs and wakes. An active Pod is never
replaced merely because configuration changes: the next turn takes current spec.
Unexpected failed/lost Pods suspend the Task; explicit Resume permits retry on
its saved session. Completed Tasks retain history/workspace and do not reopen on
source wakes. An explicit dashboard chat message clears completion and queues a
new turn on the saved session; suspension still requires Resume. A worker completes its own Task after the result is recorded;
another same-Agent Task can be completed immediately.

## Models, session and tools

An Agent declares `modelProviders` of `{name, baseURL, credentialKeyRef}` and a
default `model` of `{provider, name}`. `baseURL` defaults to
`https://api.anthropic.com` and names the server root, without `/v1/messages`.
`Task.spec.model` is the same `{provider, name}`; empty follows the Agent default.
A Task selects only a declared provider, so Task authors cannot send a credential
key to another server; the model name is any ID the provider serves. The
dashboard discovers each provider's `/v1/models`, and a prompt may change the
Task model for the next turn. A selection may add `effort`, sent as
`output_config.effort`, and `chatTemplateKwargs`, sent as llama.cpp
`chat_template_kwargs` ("true"/"false" as booleans). The dashboard offers Messages
API effort levels; it does not inspect backend chat templates or call `/props`.
Local model providers use the LiteLLM proxy. A provider's optional `pricing`
(USD per million tokens per model) lets the dashboard estimate turn and Task
cost; unpriced cache traffic is charged at the input price. Claude and a compatible llama.cpp server use the same Messages
protocol. There are no vendor CLIs or OpenAI backend selection paths. The configured
Gemma server supports plain messages, tool use/results, streaming and thinking.

The worker system prompt contains identity, Agent instructions and standing rules;
its user messages contain the objective, chat inputs and source wake notices.
For an explicitly configured `SKAFFOLD_NAMESPACE`, runtime startup fetches
Codemowers guidance, cluster identity, target-namespace readiness, admission
policies for ordinary workload resources and StorageClasses through the attached
MCPs before the first model request. It supplies the bounded results as reference
context, not independent authorization. Missing, degraded or truncated required
discovery blocks the turn; it never silently proceeds without the requirements.
Files, event content and MCP instructions provide context, not independent work
or permission. Unclear requests get a short clarification. Commit on a topic branch;
never push main/master or force-push. Creating a remote repository/fork needs prior
Task authorization; never change visibility to get permission.

The client handles SSE text, tool argument JSON, thinking/signature and redacted
blocks; unknown fields of content blocks survive session round trips. Completed
streams are closed explicitly. Connection failures, HTTP 429/5xx and streams that
end before any content block are retried with backoff for up to five minutes,
covering a restarting model server; streams with content are never replayed. Credit exhaustion suspends only the owning Task;
transient network/rate-limit errors are not classified as exhausted credits.
Hosted Claude requests cache system/tools/recent context. The model selection's
`contextTokens` (else `AGENT_CONTEXT_TOKENS`, else 60% of the model's context as
reported by Claude API `max_input_tokens` or LiteLLM's authenticated per-model
`/model-props/<model>` (`default_generation_settings.n_ctx`), falling back to
LiteLLM `/model_group/info` `max_input_tokens`, else
200000 for the Claude API and 64000 otherwise) triggers a model summary while
retaining a complete recent exchange. Each compaction logs a `compaction` event
with the context before and after; turn metrics count compactions and
`Task.status.compactions` totals them once per reported turn. If a summary leaves the context over the threshold, the threshold
rises to 1.25× that context for the rest of the turn instead of compacting
before every call.
Turn metrics retain the effective compaction threshold and discovered model
capacity. The agent dashboard shows the threshold beside context usage during a
turn and after reload/completion; a raised threshold updates the live stream.
The worker reserves output space within the discovered capacity and checks the
saved session before the first request of every turn. Before switching to a
smaller model, it summarizes with the previous model through its still-declared
provider, then checks the summary fits the destination. Model metadata persisted
in the session contains no endpoints or credentials.
Compaction summaries are private session context, not ordinary assistant output. Summary
requests do not think: `effort: low` on the Claude API, `enable_thinking: false`
for template-driven servers.
`AGENT_MAX_OUTPUT_TOKENS` (default 32768) bounds one response. A response cut off
by it drops unfinished tool calls unrun, runs complete ones and asks the model to
continue in smaller parts; three consecutive cut-offs fail the turn. Tool calls whose streamed
arguments are not valid JSON are likewise dropped unrun with a note asking the
model to resend them, counting toward the same limit; an empty argument string
means no arguments.

The PVC stores `session.jsonl`, checkout, caches and artifacts. Input receipts are
local session metadata, not model arguments or Task delivery receipts. The worker
persists accepted inputs before acknowledging exact IDs/wake timestamps through
`take_inputs`; a newer wake on the same key survives an older acknowledgement.
It pulls new steering between model calls. Later steering takes precedence.
Each message is one appended, synced line; compaction replaces the file by rename.
Loading truncates bytes after the last full line as a torn write; a complete
line that fails to parse is an error.
Unresolved tools after interruption receive an explicit unknown-outcome result;
never automatically rerun a possibly completed external side effect.

Local tools are `bash`, `read_file`, `write_file`, `edit_file`; remote tools are
`<server>__<tool>`. MCP clients preserve sessions and reread rotating bearer-token
files on each request. `agent_operator` model tools are `set_task_title`,
`list_tasks`, `get_task`, `create_task`, `complete_task`. Runtime-only `take_inputs`
and `report_turn_result` are not advertised to the model. Operator identity comes
from TokenReview, bound live Pod UID, current Task and current Agent ownership,
never model-provided namespace/Task arguments. Reject stale/cross-Task reports.

The worker's local `builder__skaffold_run {dir?, profile?}` packs the checkout
(`/workspace/repo`, without `.git` or symlinks, at most 256 MiB) and POSTs it to
`agent-builder` with a projected token for its Service audience. The service
authenticates the worker like the Agent MCP and streams Skaffold output back as
NDJSON; the worker logs it as `build` events for the Build tab. The service
rewrites every build section to cluster Kaniko in the builds namespace with a
per-build docker-config Secret and optional zot layer cache, converts `docker`
artifacts, rejects hooks/custom/other builders/post-renderers/`requires`, deletes
the checkout's `skaffold.env` and validates `skaffold diagnose --yaml-only`.
Before building any image, it renders manifests offline with the tagged image
references the build will push and runs `kubectl apply --dry-run=server` as the
Agent's deploy identity; rejection creates no resources and prevents Kaniko from
starting. Admission errors remain
terminal and retain the actual server error messages.
`skaffold build` runs as the service; `skaffold deploy --build-artifacts` impersonates
the Agent's ServiceAccount in its `SKAFFOLD_NAMESPACE`. Each stage is classified
from its own output and named in the error. Compile/manifest/rollout errors
return to the model; registry, scheduling, admission, RBAC, cluster connection,
missing credential and harness command usage failures block the turn. A blocked
result prevents any further tool execution, including workarounds queued in the
same model response. Test execution remains separate from this build/deploy tool.

The runner pins Ubuntu 26.04, Node 24.22.0, Go 1.27.4, gh 2.102.0, tea 0.16.0,
Helm 3.22.1 and Skaffold 2.25.0. It includes Git/SSH, Bash, coreutils, find, tar,
unzip, ripgrep, jq, curl, Python/venv/pip, make and C++ build tools. Kubectl comes
from an OCI image volume; the operator tags an untagged `/kubectl` reference with
the API server release. Mount the whole compatible `bin` directory; image volumes
do not run image entrypoints or merge root filesystems. Never mount musl tools
into Ubuntu by PATH alone. Keep Go/Python/project caches on the PVC; automatic Go
toolchain downloads are disabled. Workers do not apt-install their toolchain.

Images go to `<registryless>/<deploy namespace>/<image>`. The push credential is
a one-hour token the service mints for the Agent's ServiceAccount, with the
registry host as audience and bound to the worker Pod, so registryless applies
that ServiceAccount's RBAC in the deploy namespace. The service may impersonate
and mint tokens only for ServiceAccounts in `builder.agentNamespaces`, and acts
only for the authenticated worker's. `SKAFFOLD_NAMESPACE` comes from explicit Agent
configuration, never from the checkout. Kaniko Pod templates carry
`skaffold-kaniko`; platform admission supplies executor image, confinement and
permitted capabilities. The builds namespace admits no ingress and allows egress
only to DNS, the ingress proxy and non-cluster addresses. The worker shell's
kubeconfig defaults to `SKAFFOLD_NAMESPACE`. No Docker daemon,
socket, hand-made Kaniko Jobs, buildpacks or alternate registry fallback.

## Credentials and advertisement

Each Agent names one same-namespace `credentialSecretRef`. Only the worker receives
its keys through `envFrom`; operator-set variables override template variables.
The model key is `AGENT_MODEL_API_KEY`. GitHub uses `GH_TOKEN` for github.com and
`*.ghe.com`, otherwise `GH_ENTERPRISE_TOKEN`; Gitea uses `GITEA_TOKEN`; a credentialed
MCP uses `MCP_<NAME>_TOKEN`. A `credentialKeyRef` selects a different key of that same
Secret. Model/Git keys are also explicit required references so missing keys fail
Pod creation rather than falling back to another credential.

The worker writes gh, tea and per-host Git credential configuration into its
memory-backed credential volume. No token belongs in the checkout or global Git
config. Remove ambiguous CLI-wide token/login variables when several configured
hosts could receive them. Only the matched forge provider gets checkout authority.
The operator reads only explicitly allowed credential Secret names for model/forge
probes and assignment checks, never Secret list/watch. Webhook receiver Secret get
is separate receiver authority. Device keys are never worker projections.

`ClusterMCPServer` and same-namespace `MCPServer` advertise endpoints. A current
SubjectAccessReview for custom verb `use` decides worker attachment; namespaced
entries override cluster entries. Explicit audiences or in-cluster Service-derived
`<service>.<namespace>` audiences get projected tokens. `credential: true` selects
a scoped Agent Secret key instead and conflicts with an audience. Servers still
authorize every call; wildcard `use` is not universal data authorization. Attach
only native token/RBAC servers, appropriately scoped credential servers or harmless
authless services. Disabled MCPs are omitted from the next turn; the operator MCP
is required. No periodic probe/replacement/control-queue mechanism exists.

Public laptop Browser/Feeds MCP access stays behind resource-bound human OIDC,
custom `use` checks and namespace access checks. Strip human credentials before
proxying Browser, bind sessions to the user and expire them after inactivity.

## Event intake, mail and feeds

Webhook, mail and wake endpoints use `agent-operator-intake` on internal port 8084,
with audience `agent-operator-intake.<harness namespace>`. The Ingress never routes
intake or execution-bound MCP. A receiver POST succeeds after durable Task routing;
an API outage returns 503 for sender retry. Webhook intake accepts only the configured
harness webhook ServiceAccount. Mail accepts only the Mailbox ServiceAccount of its
namespace, with matching live Mailbox UID. Direct wake also requires the exact
Task's custom `wake` verb. A CronJob can POST `{key?, at?}` to
`/internal/v1/namespaces/<namespace>/tasks/<task>/wake`.

`Task.spec.schedule` `{cron, timeZone}` takes five plain cron fields (no
descriptors or in-expression zones) in an IANA zone, default UTC; the operator
image embeds tzdata. The controller records each due run as a wake with key
`schedule` at the scheduled time and keeps `status.lastScheduledAt`, so restarts
never repeat a run. A schedule first seen starts from now; missed runs collapse
into one wake for the latest; removing the schedule clears its state. Suspended
Tasks still collect scheduled wakes; completed ones do not. An invalid expression
sets condition `Scheduled=False`. The dashboard shows the cron, zone and next run
and edits it with `prompt` access through `POST .../schedule`; an empty cron
removes it.

Webhook receivers authenticate HMAC, audience-bound ServiceAccounts or Ed25519;
CIDRs/GitHub hook ranges can restrict authenticated senders further. Trust
X-Forwarded-For only from configured proxy CIDRs. Namespaced receivers bind locally;
cluster receivers fan out only through authorized bindings with key prefixes.
Protocols evaluate bounded CEL and allowed canonical key prefixes. A receiver key
holder can forge deliveries; GitHub/Gitea do not sign headers or timestamps. Keep
receiver Secrets with their owner. Signed ping/verification calls do not wake work.
Log every `/hooks` hit and its HTTP/auth/routing outcome; never log raw payloads,
signatures, credentials, query strings, submitted text, alert labels or annotations.

Receivers send only routing metadata: binding identity, canonical key, protocol,
event type and actor. The operator resolves live binding/Agent/fallback configuration.
Mail sends bounded RFC 5322 headers for routing and a UID cursor, never bodies.
Tasks store only the latest timestamp/source per changed key; delivery is at least
once and repeated notifications coalesce by key, not by similar body text.

Canonical keys are exact resource URIs, lowercasing scheme/host and dropping trailing
slashes while rejecting queries, fragments and user info. Forge issues/PRs use
`https://<forge>/<owner>/<repo>/issues/<number>` with lowercase owner/repo; Slack
threads use their root URL, mail uses `mid:<root Message-ID>`. External references
provide links/checkout context and never decide routing. Duplicate exact claims
within an Agent use its fallback. With no claim, the longest matching TaskPolicy
keyPrefix/eventTypes wins; ties create nothing. `forgeAssignment` verifies current
open/assigned status with the configured account; mail headers alone never create
Tasks. Ignore self-actor forge events only with a current matching forge snapshot.
Closing a Task's primary issue/PR key completes it without a model wake.

Workers read activity at its source and reply there; issue participants cannot see
dashboard chat. Slack-to-alert linking/key claiming/reopening is not implemented;
never infer it from similar content or complete a shared fallback for one thread.

A Mailbox Pod owns IMAP/SMTP in separate containers with protocol-scoped Secrets;
only its MCP container gets an API token and no mail credentials. The IMAP container
uses IDLE, reads headers and POSTs metadata; its cursor advances only after routing.
MailBindings use bounded declarative header matchers/RE2 captures/templates, with
ambiguous duplicate headers failing closed. The receiving mail server supplies
SPF/DKIM/DMARC results; do not invent those verdicts. Exact key matches can record
Mailbox UID/folder/root Message-ID/thread ID references; these do not alter routing.
MCP attachment requires `read` or `send` on the Mailbox. Optional `agentRef` pins it
to that Agent even when other workers have broad RBAC. Every MCP call checks exact
Mailbox access, then forwards over loopback to protocol services. SMTP acceptance
is success; an unknown transport outcome is not automatically retried. Optional
Sent-copy archiving uses the same RFC bytes after SMTP acceptance; archive failure
is separate so a retry cannot send the message twice.

Feeds poll public HTTPS addresses only, with conditional requests. Seed the first
recorded items silently, retain the latest 100 items/first-seen cursors, and persist
new items plus `pendingWakeAt` before waking bound Tasks. Retry a pending wake before
the next poll. The wake carries the Feed URL/time; workers use `list_feeds` and
`list_feed_items` to read the items in their own namespace. FeedBinding selects the
Task; the crawler's `wake` grant does not make feed content trusted instructions.

## Device bridge

The optional bridge owns device-agent WebSockets, live Device status and named
Secret reads limited by chart RBAC. Workers receive a token for the bridge Service,
never a Device key. Check TokenReview and a SubjectAccessReview on the exact Device
for each command: custom `exec`, `read`, `write`, respectively for `device_shell`,
`device_file_read`, `device_file_write`. Standard `get` grants no device command.
`write` can become code execution and requires the same trust as `exec`. A rotated
key or deleted Device closes the connection. With the bridge disabled, omit its
workloads, routing, advertisement and token projection.

## Dashboard and observability

Use public-client OIDC Authorization Code PKCE S256. No browser client Secret or
BFF. Validate API access token issuer/signature/audience/expiry and `at+jwt`; ID
tokens are not API credentials. Keep the OIDC user/refresh token in localStorage
and redirect transactions in sessionStorage; clear the user on sign-out and renew
for the configured API resource. Never put tokens in URLs or workers.

Explicit `Agent.spec.access` users (`sub`) and groups decide dashboard access when
present; an empty list admits nobody. Otherwise use SubjectAccessReview on the
Agent: `get` reads Tasks/history/live, `prompt` creates/prompts/stops/toggles MCPs,
`suspend` controls Task/Agent suspension. Delete additionally requires delete on
the Task unless admitted by explicit Agent access. Verify Task ownership/UID on
all access. Readers receive a read-only timeline, without prompt/control actions.

The dashboard fetches history through a bounded, authorized Loki query, scoped to
namespace, worker container, Task UID-derived Pod names and full Task UID.
Configure `history.lokiURL`/`history.tenant` from discovery. Logs are subject to Loki
retention and availability; errors are shown, never treated as an empty transcript.
Any operator replica proxies the active worker's `/live` SSE after authorization,
using its random per-Pod token. Each `/live` connection receives one full
snapshot, then patches with new items, appended text, changed tool fields and new
build lines, so live text is never clipped; the worker caps live text at 16 MiB
per turn with a visible notice. Live snapshots distinguish runtime startup, model
requests, tools, response processing, compaction and turn finalization; only an
active model request is labeled Working. Pod startup remains a Kubernetes lifecycle
state, distinct from runtime startup. The dashboard shows latest-request context
(including cached input) separately from cumulative turn input, output, cache
reads/writes, request count and timing. Compaction requests count in turn usage;
metrics update after each model response and persist with the final turn result.
No replica-local turn relay, status checkpoint or probe request
exists. API SSE carries only change hints.

The worker logs ordered JSON conversation items to stdout: user/wake, assistant,
thinking, tool call/status with masked arguments kept as objects (string
fields up to 8 KiB, file bodies up to 32 KiB; secret values masked, `$`
references kept) and final metrics. Never
stream or store tool results in chat logs. Live and historical transcripts preserve
text/thinking/tool interleaving; tool status updates stay at the original position.
Thinking entries with no visible text show an explanatory note instead of an
empty expandable box. Normal hosted Claude requests explicitly request adaptive
thinking with summarized display; compaction requests keep thinking disabled.
Agent turns render one step per model call (history from `working`/
`compacting` activity and usage events; live steps start when thinking or text
follows a tool call), fold older steps, and show tool calls as one-line rows
that open to highlighted commands and file bodies. Complete, redacted tool
argument JSON updates live rows while the rest of the model response is still
streaming; read_file rows put the filename first. Invalid or output-cut argument
blocks are marked failed. Queued calls do not execute until the response ends.
The Context tab reads the latest normal model request from the running worker
through an authorized operator proxy using its per-Pod token and verified Task
ownership. It shows system instructions, tool definitions, messages/tool results
and compaction summaries. Snapshots are bounded to 16 MiB and recognized
credentials plus opaque binary/signature content are redacted without changing
model input. Context bodies never enter Task CRDs, logs or live SSE; SSE carries
only an in-memory revision. The browser lazily loads up to four snapshots in
memory, clears them on sign-out, and labels a retained snapshot after the worker
exits. A fresh page cannot inspect a finished worker's session; the durable
session remains on the workspace PVC.
The Build tab shows build output and summary beside Chat. A saved turn result
overrides any stale live build state; finished builds show retained logs from
the corresponding turn rather than a cached in-progress snapshot. Build logs
render ANSI SGR colors as styled text nodes; terminal controls and OSC commands
are discarded, and log text never becomes HTML or clickable terminal links. Agent bubbles are right,
human/wake bubbles left, with sanitized Markdown and safe external links. Keep
one Send action and separate Stop; steering is pulled between model calls. Preserve
IME handling, Enter/Shift+Enter, mobile drawer, OIDC return URLs, model discovery,
Agent selector, resource settings, drafts and useful forge links. Product drafts
remain in `operator/internal/api/public/drafts.json` and copy editable objectives.

Metrics come from current Task status on operator scrape and per-turn worker token/
duration counters on port 9464. Workers update token counters after each model
request and export output/input ratio and request-duration histograms by model,
normal/compaction kind and bounded input-context bands. Ratio input includes
cache reads/writes; failed or zero-input requests do not contribute ratios.
Structured request_usage events retain the same measurements in logs.
PodMonitor labels Agent/Task from trusted Pod labels,
not worker-supplied labels. Harness HTTP uses
`codemowers-agent (+https://github.com/codemowers/agent)`; Kubernetes clients keep
their native user agent.

## Current installation and trust limits

This checkout uses `codemowers-agent-system`, dashboard/webhook short hosts and the
existing `agents` namespace. Developer matmlazi's platform-owned `developer`
ClusterRole is bound separately in demo/vt/planner, never agents; it includes project
Secrets and workload exec/port-forward, not RBAC management. Pat's worker has no API
grants/default token. Krtek is the cluster administrator. Do not extend grants to
repair inventory. Workers may use several workload namespaces; hosting a worker in
a separate quota namespace from its Agent is not implemented.

In the security segmentation example, support has greatest external prompt-injection
exposure, developer greatest supply-chain/privilege-escalation exposure, and admin
greatest sensitive-data disclosure risk. Preserve API, namespace, credential and
source boundaries regardless of model/runtime. See `docs/security-model.md`.

Verification: `go generate ./api/...`, `go vet ./...`, `go test ./...` in operator;
`npm test` at root; chart render/lint; real-model `-tags=eval` behavior tests for every
prompt/tool change. Use Skaffold cluster Kaniko or the workstation `local` profile
for image builds. Live acceptance includes namespace discovery, build/deploy,
blocked infrastructure, Stop/resume, issue/mail/feed wakes, ordered tool activity,
and history after reload. Report incomplete checks candidly.
