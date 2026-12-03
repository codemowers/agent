# Agent

A Kubernetes-native GitOps agent harness. Agents define credential and permission
domains; Tasks retain a workspace and run one Pod per model turn. A native Go loop
uses the Anthropic Messages API with Claude or a compatible server such as llama.cpp.
It uses local file/shell tools and RBAC-advertised MCP servers. There are no coding
CLI wrappers or message broker.

The model calls `builder__skaffold_run` to build and deploy. The worker sends its
checkout to the harness build service, which runs Skaffold with cluster Kaniko
in a shared builds namespace, pushes to Registryless as the Agent's
ServiceAccount and deploys while impersonating it. The model writes artifacts
and manifests only. Failed infrastructure stops the turn instead of inviting
another builder, registry or privilege workaround.

The operator serves a public-client OIDC dashboard, Task API, execution-bound Agent
MCP and authenticated internal event intake. Webhooks, mail, feeds and scheduled
wake requests record changed source keys; workers read the activity at its source.
Chat and build logs go to Loki. Any operator replica can authorize and proxy the
active worker's SSE stream. Chat interleaves text, thinking and tool calls in their
original order; a separate Build tab displays build output.

See [AGENTS.md](AGENTS.md) for the implementation contract and
[the security model](docs/security-model.md) for boundaries and limitations.

## Requirements

- Kubernetes 1.36+, OCI image volumes and user namespace support,
  or a supported Kata runtime enforced by platform admission.
- Existing harness, Agent and workload namespaces with approved storage,
  registry push/pull access, quotas, confinement and workload admission.
- The cluster's OIDCClient integration and an existing Loki query endpoint.
- Skaffold 2.25.0 and Helm. This checkout's cluster Kaniko build uses
  `zot-registry-cluster-push-kaniko` in the harness namespace.
- Registryless accepting ServiceAccount tokens for application images
  (`builder.registryHost`), and `builder.agentNamespaces` listing the namespaces
  of Agent ServiceAccounts.

Namespace administrators provision Agents, credential Secrets, ServiceAccounts
and grants. The operator creates turn Pods/PVCs and owns Task status. Developer
workload grants belong in project namespaces, not the shared `agents` namespace
that holds worker credentials. See [examples/rbac.yaml](examples/rbac.yaml) and
[project grants](examples/project-developers.yaml).

Discover target identity, readiness, admission, schemas and exact access through
Codemowers/Driftmower before applying examples. Examples do not establish that
an API or hostname convention exists on another cluster. The chart does not
create namespaces or install platform operators.

## Configure an Agent

An Agent names one same-namespace credential Secret. Every key reaches only its
worker container. The default model key is `AGENT_MODEL_API_KEY`; forge keys are
`GH_TOKEN`, `GH_ENTERPRISE_TOKEN` or `GITEA_TOKEN`. A provider/model can select a
different key of the same Secret with `credentialKeyRef`. Missing required model
or forge keys prevent the Pod from starting. Keep credentials out of Git.

```yaml
apiVersion: codemowers.ai/v1alpha1
kind: Agent
metadata:
  name: developer
  namespace: agents
spec:
  credentialSecretRef:
    name: developer-credentials
  modelProviders:
    - name: anthropic
      # baseURL defaults to https://api.anthropic.com
  model:
    provider: anthropic
    name: claude-sonnet-4-6
  access:
    users: [your-oidc-subject]
  resources:
    requests: {cpu: 100m, memory: 256Mi}
    limits: {memory: 2Gi}
  template:
    spec:
      serviceAccountName: agent-worker-developer
      containers:
        - name: worker
          env:
            - name: SKAFFOLD_NAMESPACE
              value: demo
          volumeMounts:
            - name: workspace
              mountPath: /workspace
  volumeClaimTemplates:
    - metadata:
        name: workspace
      spec:
        accessModes: [ReadWriteOnce]
        storageClassName: your-approved-class
        resources:
          requests:
            storage: 20Gi
```

Each `modelProviders` entry is one Messages API server. Set its `baseURL` to a
compatible server root, such as
`http://litellm.llm.svc.cluster.local:4000`, without `/v1` or
`/v1/messages`, and put its API key in the Secret. `model` is the default for
Tasks. The dashboard lists every provider's `/v1/models`; a Task, or a chat
message, can pick any listed model, but never a server the Agent does not declare.
The example Agents route local models through LiteLLM; backend template and context
discovery is not performed. Configure `contextTokens` explicitly when needed.

Agent instructions join the system prompt. A model selection's `contextTokens`
sets the context size that triggers session compaction; it defaults to 200000
for the Claude API and 64000 for other servers. Task model/resource
overrides apply to the next turn. The worker has the Agent ServiceAccount token;
its RBAC decides what the model's shell can do, what the build service deploys
and where Registryless accepts its images.

[MCP registrations](examples/mcp-servers.yaml) advertise tools; custom RBAC `use`
on a registration decides attachment. Services get their own audience-bound
projected tokens. Credentialed external MCPs use `MCP_<NAME>_TOKEN` from the
Agent Secret. Each MCP server must still authorize its own calls.

The runner includes Node, Go, Python, Git, SSH, gh, tea, Helm, Skaffold and ordinary
project tools. Kubectl is an OCI image volume, pinned to the API server version
when its reference is untagged. Model/forge credentials and generated CLI login
files stay in memory-backed volumes; checkout, session, caches and artifacts stay
on the Task PVC. Python dependencies belong in workspace virtual environments.

## Build and deploy the harness

Copy `skaffold.env.example` to the ignored `skaffold.env` and supply the verified
context, existing harness namespace, registry repository, dashboard API resource,
webhook origin/proxy CIDRs and Loki URL/tenant. Provision the cluster MCP ConfigMap
separately; it contains deployment-specific MCP URLs.

Generate and apply the CRDs before the application resources. The Agent CRD needs
server-side apply because it exceeds client-side apply's annotation limit.

```sh
cd operator
go generate ./api/...
cd ..
kubectl --context your-verified-context apply --server-side -f chart/crds/
skaffold dev --rpc-http-port=50052
```

Skaffold's cluster Kaniko builder produces `agent`, `agent-runner` and
`agent-mailbox`. The scratch `agent` image contains all Go programs; chart
container commands select operator, webhook, feeds and device bridge. The runner
adds the toolchain and copies the worker/builder binaries. Image ConfigMaps supply
worker and Mailbox images to the operator.

For workstation builds with a local Docker daemon and registry login, use
`skaffold run -p local`. Workers themselves have no Docker daemon or socket and
must use their builder tool. Do not substitute builders or registries after a
failed build.

Important chart settings:

| Setting | Purpose |
| --- | --- |
| `operator.apiResource` | Public dashboard origin plus `/api`, used as the OIDC API audience |
| `operator.credentialSecretNames` | Exact Secret names the operator may get for model/forge discovery |
| `webhook.enabled`, `webhook.publicOrigin`, `webhook.trustedProxies` | Authenticated event receiver and trusted ingress proxy CIDRs |
| `history.lokiURL`, `history.tenant` | Existing Loki query endpoint and optional tenant |
| `feeds.enabled` | Public Feed crawler and its worker MCP |
| `deviceBridge.enabled`, `deviceBridge.secretNames` | Optional device bridge and exact allowed Device Secret names |
| `imageRepository`, `imageDigests` | Release image repository and immutable digests |

Disabled components omit their workload/routing/advertisement. The deployment
uses the platform's OIDC owner Secret; browsers never receive Kubernetes, model,
forge, mail or device credentials.

## Tasks

Create a Task from the authenticated dashboard or declare one with a same-namespace
Agent reference:

```yaml
apiVersion: codemowers.ai/v1alpha1
kind: Task
metadata:
  name: review-build
  namespace: agents
spec:
  agentRef: developer
  objective: Review the repository's build failure and propose a fix on a topic branch.
```

The objective is delivered once. Chat messages queue durably until a worker
persists them in its session. New steering is pulled between model calls. Later
steering takes precedence. Stop deletes the active Pod; follow-ups start a new
Pod on the same checkout/session. Suspend keeps new turns from starting while
inputs accumulate. Agent suspension applies to all its Tasks without changing
each Task's own suspension. Failed/lost workers suspend their Task for explicit
resume. Deleting a Task deletes its owned Pod/PVC; stopping it does not delete
workloads it previously deployed.

`coalesceSeconds` is the minimum spacing between event-started turns, overridden
per Task, defaulting to its Agent then 180 seconds. Chat starts immediately.
Tasks that complete retain their workspace/history and do not wake on later
notifications. The latest turn summary and measurements are bounded Task status;
full visible conversation/history comes from worker logs in Loki. History is
subject to Loki availability and retention. No tool result bodies are exposed in
chat history; text/thinking/tool activity retain their relative order.

When an Agent configures `SKAFFOLD_NAMESPACE`, its worker fetches engineering
and admission/storage requirements into the model's context before the first
request. Missing or incomplete required discovery blocks the turn. The build
service renders and checks manifests with server-side admission as the Agent
before building images, so rejected manifests do not waste an image build.

## Event sources

A WebhookReceiver names a protocol and authenticated senders; WebhookBindings
select Agent/fallback routing and permitted key prefixes. Cluster receivers fan
out across authorized namespace bindings. HMAC, audience-bound ServiceAccounts
or Ed25519 authenticate senders; source CIDRs/GitHub hook addresses can additionally
restrict them. Signed pings are acknowledged without creating work. See
[webhook examples](examples/webhooks/).

Canonical resource keys route exactly within one Agent. A TaskPolicy can create
an unclaimed Task, with the most specific matching prefix/event types winning;
ambiguous policies create nothing. Forge assignment verification checks the
configured account and current open/assigned state. The worker reads the issue/PR
through gh/tea and replies there, where participants can see it. Notifications
carry routing metadata, not issue bodies or comment text.

Mailboxes provide independent IMAP/SMTP containers with protocol-scoped Secret
projections and a token-authenticated MCP. MailBindings match bounded headers;
bodies never decide routing. The Mailbox's cursor advances after the operator
accepts the route. Custom `read`/`send` RBAC grants access; optional `agentRef`
pins a Mailbox to an Agent. SMTP acceptance and optional Sent-copy archive errors
are separate outcomes to avoid duplicate sends. See [mail examples](examples/).

Feeds poll public HTTPS RSS/Atom/JSON Feed URLs. First items seed silently; later
items are saved before bound Tasks are woken. Workers read items through the
Feeds MCP using first-seen cursors. Feed content is external input, not authority.

For a schedule, set `spec.schedule` on the Task, or use the Schedule row in the
dashboard's Task header or the new-task form:

```yaml
spec:
  schedule:
    cron: "0 7 * * *"          # five fields: minute hour day month weekday
    timeZone: Europe/Tallinn   # IANA zone; empty means UTC
```

Each run wakes the Task under the key `schedule`; turns still follow coalescing,
suspension and completion. Adding a schedule never fires a past run, and runs
missed while the operator was down become one wake when it returns.

An external scheduler with custom `wake` access on the exact Task can instead POST
`{"key":"https://the-source.example/"}` to
`http://agent-operator-intake.<harness-namespace>.svc.cluster.local/internal/v1/namespaces/<namespace>/tasks/<task>/wake`,
using a projected token for `agent-operator-intake.<harness-namespace>`. `at` is an
optional source timestamp. This endpoint is internal and absent from Ingress.

## Verify changes

```sh
cd operator
go generate ./api/...
go vet ./...
go test ./...
cd ..
npm test
helm lint chart --set operator.apiResource=https://example.test/api
```

The real-model behavior suite uses fake MCP/forge/build services and never deploys:

```sh
cd operator
MODEL_URL=https://your-server MODEL_NAME=your-model \
  go test -tags=eval ./internal/loop -run TestModelBehavior -v -count=1
```

Supply `AGENT_MODEL_API_KEY` through your existing environment, not command-line
arguments or committed files. The suite covers namespace discovery, a vague
request, project creation/build, a blocked build and reading/replying to an issue.
The `.spike` probe checks the server's Messages API without writing its model key
to the workstation. Run live acceptance on a development Agent after image/rollout
checks: build/deploy, blocked infrastructure, Stop/resume, source wakes, ordered
chat/tools and history after reload.

Workers expose `agent_worker_output_input_ratio` and
`agent_worker_model_request_duration_seconds` histograms on port 9464, labeled by
`model`, `kind` (`normal` or `compaction`) and `context_band` (8k through 512k+
input ranges). Input includes cached tokens. Each successful request with nonzero
input contributes one ratio observation; failed requests contribute latency only.
Token counters update per request. The same measurements are retained as
`request_usage` log events so short worker lifetimes do not lose all observations
between Prometheus scrapes. These measure token efficiency and latency, not answer
quality; compare them with task outcomes before choosing a compaction threshold.

For example, compare median output/input ratio across context ranges:

```promql
histogram_quantile(0.5,
  sum by (le, model, context_band) (
    rate(agent_worker_output_input_ratio_bucket{kind="normal"}[1d])
  )
)
```
