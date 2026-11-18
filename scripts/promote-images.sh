#!/usr/bin/env bash
# Promote deployed ee-lte-1 harness images to ee-west-1 without rebuilding.
# Like ../driftmower/scripts/promote-images.sh, images stay in the source Zot;
# only its pull Secret is copied. Model/forge/device credentials are not copied.
# Local cluster defaults: keep this file in .git/info/exclude.
set -euo pipefail

usage() {
  cat <<'HELP'
Usage: scripts/promote-images.sh [--dry-run] [source-context [destination-context...]]
Defaults: admin@ee-lte-1.codemowers.io -> admin@ee-west-1.codemowers.io

Requires existing codemowers-agent-system and agents namespaces, platform
operators, and registry reachability from destination nodes. Never creates
namespaces. Source must first be deployed from this checkout.

Target settings come from its existing OIDCClient/operator/webhook objects.
For a first deployment, supply PROMOTE_OPERATOR_API_RESOURCE and
PROMOTE_WEBHOOK_PUBLIC_ORIGIN explicitly; PROMOTE_WEBHOOK_TRUSTED_PROXIES
optionally supplies the destination proxy CIDRs. A running skaffold dev on
the destination may replace promoted images on its next rebuild.

--dry-run reads and prints the plan; no Secrets or resources are changed.
HELP
}

dry_run=false
case ${1:-} in
  --help|-h) usage; exit 0 ;;
  --dry-run) dry_run=true; shift ;;
  --*) usage >&2; exit 2 ;;
esac
source_ctx=${1:-admin@ee-lte-1.codemowers.io}
(($# == 0)) || shift
destinations=("${@:-admin@ee-west-1.codemowers.io}")
ns=codemowers-agent-system
worker_ns=agents
release=agent-operator
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
for command in kubectl jq skaffold; do command -v "$command" >/dev/null || { echo "Missing $command" >&2; exit 1; }; done
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

kubectl --context "$source_ctx" -n "$ns" get \
  deploy/agent-operator deploy/agent-operator-webhook deploy/agent-devices deploy/agent-feeds \
  cm/agent-worker-image cm/agent-mailbox-image -o json >"$work/source.json"
jq '
  def container($name; $container): [.items[] | select(.kind == "Deployment" and .metadata.name == $name)
    | .spec.template.spec.containers[] | select(.name == $container) | .image][0];
  def config($name): [.items[] | select(.kind == "ConfigMap" and .metadata.name == $name) | .data.image][0];
  {builds: [
    {imageName: "agent-worker", tag: config("agent-worker-image")},
    {imageName: "agent-mailbox", tag: config("agent-mailbox-image")},
    {imageName: "agent-operator", tag: container("agent-operator"; "operator")},
    {imageName: "agent-webhook", tag: container("agent-operator-webhook"; "webhook")},
    {imageName: "agent-devices", tag: container("agent-devices"; "bridge")},
    {imageName: "agent-feeds", tag: container("agent-feeds"; "crawler")}]}' \
  "$work/source.json" >"$work/artifacts.json"
jq -e '.builds | all(.tag != null and (.tag | test("@sha256:[a-f0-9]{64}$")))' "$work/artifacts.json" >/dev/null || {
  echo 'All six source images must exist and be pinned by digest; deploy the source first.' >&2; exit 1;
}
registry=$(jq -r '.builds[0].tag | split("/")[0]' "$work/artifacts.json")
[[ $registry =~ ^zot\.registry\.([a-z0-9-]+)\. ]] || { echo 'Expected the configured source Zot registry.' >&2; exit 1; }
secret=zot-registry-${BASH_REMATCH[1]}-pull
jq -e --arg prefix "$registry/" '.builds | all(.tag | startswith($prefix))' "$work/artifacts.json" >/dev/null || {
  echo 'Source images use several registries; one copied pull Secret would not cover them.' >&2; exit 1;
}
echo "Images from $source_ctx:"
jq -r '.builds[] | "  \(.imageName)\t\(.tag)"' "$work/artifacts.json"
source_api=$(kubectl --context "$source_ctx" config view --minify -o jsonpath='{.clusters[0].cluster.server}')

# Preflight every destination before copying any credential.
for index in "${!destinations[@]}"; do
  ctx=${destinations[$index]}
  target_api=$(kubectl --context "$ctx" config view --minify -o jsonpath='{.clusters[0].cluster.server}')
  [[ $source_api != "$target_api" && $ctx != "$source_ctx" ]] || { echo 'Source and destination must differ.' >&2; exit 1; }
  kubectl --context "$ctx" get namespace "$ns" "$worker_ns" >/dev/null
  for crd in oidcclients.codemowers.cloud rabbitmqclusters.rabbitmq.com exchanges.rabbitmq.com queues.rabbitmq.com bindings.rabbitmq.com policies.rabbitmq.com; do
    kubectl --context "$ctx" get crd "$crd" >/dev/null
  done
  # Optional objects can be absent on a first deployment; authorization and
  # discovery errors still fail instead of silently selecting source settings.
  kubectl --context "$ctx" -n "$ns" get oidcclient "$release" --ignore-not-found -o json >"$work/oidc-$index.json"
  kubectl --context "$ctx" -n "$ns" get deploy "$release" --ignore-not-found -o json >"$work/operator-$index.json"
  kubectl --context "$ctx" -n "$ns" get deploy "$release-webhook" --ignore-not-found -o json >"$work/webhook-$index.json"
  api_resource=${PROMOTE_OPERATOR_API_RESOURCE:-$(jq -r '.spec.allowedResources[0] // empty' "$work/oidc-$index.json")}
  webhook_origin=${PROMOTE_WEBHOOK_PUBLIC_ORIGIN:-$(jq -r '[.spec.template.spec.containers[].env[]? | select(.name == "AGENT_WEBHOOK_ORIGIN") | .value][0] // empty' "$work/operator-$index.json")}
  trusted_proxies=${PROMOTE_WEBHOOK_TRUSTED_PROXIES-$(jq -r '[.spec.template.spec.containers[].env[]? | select(.name == "WEBHOOK_TRUSTED_PROXIES") | .value][0] // empty' "$work/webhook-$index.json")}
  [[ $api_resource == https://*/api && $webhook_origin == https://* ]] || {
    echo "$ctx needs explicit destination PROMOTE_OPERATOR_API_RESOURCE and PROMOTE_WEBHOOK_PUBLIC_ORIGIN." >&2; exit 1;
  }
  jq -n --arg api "$api_resource" --arg webhook "$webhook_origin" --arg proxies "$trusted_proxies" \
    '{api: $api, webhook: $webhook, proxies: $proxies}' >"$work/target-$index.json"
  echo "== $ctx: pull Secret $secret in $ns and $worker_ns; API $api_resource"
done
if $dry_run; then echo 'Dry run: no credentials copied and no resources changed.'; exit 0; fi

# Keep the credential in memory and send it only to the selected Kubernetes
# APIs. Strip source metadata and reflector annotations; never copy push keys.
pull_secret=$(kubectl --context "$source_ctx" -n "$ns" get secret zot-registry-cluster-pull -o json |
  jq --arg name "$secret" '{apiVersion: "v1", kind: "Secret", type, data, metadata: {name: $name}}')
[[ $(jq -r '.type' <<<"$pull_secret") == kubernetes.io/dockerconfigjson ]] || { echo 'Source pull Secret is not a Docker config.' >&2; exit 1; }
for index in "${!destinations[@]}"; do
  ctx=${destinations[$index]}
  for target_ns in "$ns" "$worker_ns"; do
    kubectl --context "$ctx" -n "$target_ns" apply -f - <<<"$pull_secret"
  done
  # Skaffold does not render chart/crds. Upgrade the generated API first.
  kubectl --context "$ctx" apply --server-side -f "$root/chart/crds/"
  (cd "$root" && env -u SKAFFOLD_DEFAULT_REPO -u SKAFFOLD_KUBE_CONTEXT \
    IMAGE_PULL_SECRETS="$secret" \
    AGENT_OPERATOR_API_RESOURCE="$(jq -r .api "$work/target-$index.json")" \
    AGENT_WEBHOOK_PUBLIC_ORIGIN="$(jq -r .webhook "$work/target-$index.json")" \
    AGENT_WEBHOOK_TRUSTED_PROXIES="$(jq -r .proxies "$work/target-$index.json")" \
    skaffold deploy --kube-context "$ctx" --namespace "$ns" --build-artifacts "$work/artifacts.json")
done
