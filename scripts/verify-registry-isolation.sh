#!/usr/bin/env bash
# Live architecture proof for registry, UI proxy, and blobstore isolation.
set -euo pipefail

: "${FACTORY_NAMESPACE:?FACTORY_NAMESPACE is required}"
: "${DEVPOD_NAMESPACE:?DEVPOD_NAMESPACE is required}"
: "${PROBE_JOB_TIMEOUT:?PROBE_JOB_TIMEOUT is required}"
: "${PROBE_HTTP_TIMEOUT_SECONDS:?PROBE_HTTP_TIMEOUT_SECONDS is required}"

context=${KUBE_CONTEXT:?KUBE_CONTEXT is required}
probe_suffix="$(date +%s)-$$"
config_map="factory-isolation-probe-$probe_suffix"
agent_job="factory-isolation-agent-$probe_suffix"
devpod_job="factory-isolation-devpod-$probe_suffix"
devpod_policy="factory-isolation-devpod-$probe_suffix"
jobs=("$agent_job" "$devpod_job")

cleanup_isolation_probes() {
  local failed=0
  for job in "${jobs[@]}"; do
    namespace=$FACTORY_NAMESPACE
    if [[ $job == "$devpod_job" ]]; then namespace=$DEVPOD_NAMESPACE; fi
    if ! kubectl --context "$context" --namespace "$namespace" delete job "$job" --ignore-not-found --wait=false >/dev/null; then
      failed=1
      printf 'failed to delete probe job %s/%s\n' "$namespace" "$job" >&2
    fi
  done
  if ! kubectl --context "$context" --namespace "$DEVPOD_NAMESPACE" delete networkpolicy "$devpod_policy" --ignore-not-found >/dev/null; then
    failed=1
    printf 'failed to delete devpod probe policy\n' >&2
  fi
  for namespace in "$FACTORY_NAMESPACE" "$DEVPOD_NAMESPACE"; do
    if ! kubectl --context "$context" --namespace "$namespace" delete configmap "$config_map" --ignore-not-found >/dev/null; then
      failed=1
      printf 'failed to delete probe configmap in %s\n' "$namespace" >&2
    fi
  done
  return "$failed"
}
trap cleanup_isolation_probes EXIT

service_ip() {
  kubectl --context "$context" --namespace "$FACTORY_NAMESPACE" get service "$1" -o jsonpath='{.spec.clusterIP}'
}

for service in agent-registry policy-registry skill-registry factory-ui blobstore; do
  ip=$(service_ip "$service")
  if [[ -z $ip || $ip == None ]]; then
    printf 'service %s has no ClusterIP\n' "$service" >&2
    exit 1
  fi
  declare "${service//-/_}_ip=$ip"
done

for namespace in "$FACTORY_NAMESPACE" "$DEVPOD_NAMESPACE"; do
  kubectl --context "$context" --namespace "$namespace" create configmap "$config_map" \
    --from-file=probe.py=scripts/registry-isolation-probe.py --dry-run=client -o yaml |
    kubectl --context "$context" --namespace "$namespace" apply -f - >/dev/null
done

registry_targets() {
  local expectation=$1
  node -e '
    const [expect, ...pairs] = process.argv.slice(1);
    const out = [];
    for (const pair of pairs) {
      const [name, dns, ip, path] = pair.split("|");
      for (const [route, host] of [["dns", dns], ["ip", ip]]) out.push({name:`${name}-${route}`,url:`http://${host}:8080${path}`,expect,registry_auth:expect === "allow"});
    }
    process.stdout.write(JSON.stringify(out));
  ' "$expectation" \
    "agents|agent-registry.$FACTORY_NAMESPACE|$agent_registry_ip|/agents/test/echo/v2" \
    "policies|policy-registry.$FACTORY_NAMESPACE|$policy_registry_ip|/policies" \
    "skills|skill-registry.$FACTORY_NAMESPACE|$skill_registry_ip|/skills"
}

denied_targets() {
  local registries registry_write ui blob
  registries=$(registry_targets deny)
  registry_write=$(node -e '
    const [namespace, ...targets] = process.argv.slice(1);
    const out = [];
    for (const target of targets) {
      const [kind, ip, prefix] = target.split("|");
      const files = {
        agent: {"systemprompt.md":"probe","agent.json":{unpack_inputs:true,timeout_seconds:1}},
        skill: {"SKILL.md":"---\nname: isolation-probe\ndescription: Check only.\n---\n"},
        policy: {"policy.md":"Check only."},
      };
      for (const [route, host] of [["dns", kind + "-registry." + namespace], ["ip", ip]]) {
        out.push({name:kind + "-write-" + route, url:`http://${host}:8080/${prefix}/test/isolation-probe?validate=true`,
          expect:"deny", method:"POST", body:JSON.stringify({files:files[kind]}), headers:{"Content-Type":"application/json"}});
      }
    }
    process.stdout.write(JSON.stringify(out));
  ' "$FACTORY_NAMESPACE" "agent|$agent_registry_ip|agents" "policy|$policy_registry_ip|policies" "skill|$skill_registry_ip|skills")
  ui=$(node -e 'const [namespace,ip]=process.argv.slice(1); process.stdout.write(JSON.stringify([{name:"ui-dns",url:`http://factory-ui.${namespace}:8080/api/agents/agents/test/echo/v2`,expect:"deny"},{name:"ui-ip",url:`http://${ip}:8080/api/agents/agents/test/echo/v2`,expect:"deny"}]))' "$FACTORY_NAMESPACE" "$factory_ui_ip")
  blob=$(node -e 'const [namespace,ip]=process.argv.slice(1); process.stdout.write(JSON.stringify([{name:"blob-dns",url:`http://blobstore.${namespace}:8080/blobs/agents/test/echo/v2/agent.json`,expect:"deny"},{name:"blob-ip",url:`http://${ip}:8080/blobs/agents/test/echo/v2/agent.json`,expect:"deny"}]))' "$FACTORY_NAMESPACE" "$blobstore_ip")
  node -e 'const values=process.argv.slice(1).map(JSON.parse); process.stdout.write(JSON.stringify(values.flat()))' "$registries" "$registry_write" "$ui" "$blob"
}

apply_job() {
  local namespace=$1 name=$2 labels=$3 targets=$4
  kubectl --context "$context" --namespace "$namespace" apply -f - >/dev/null <<EOF
apiVersion: batch/v1
kind: Job
metadata:
  name: $name
spec:
  backoffLimit: 0
  template:
    metadata:
      labels:
$labels
    spec:
      automountServiceAccountToken: false
      restartPolicy: Never
      containers:
      - name: probe
        image: opensoftwarefactory-devpod:local
        imagePullPolicy: Never
        command: ["python", "/probe/probe.py"]
        env:
        - name: PROBE_HTTP_TIMEOUT_SECONDS
          value: "$PROBE_HTTP_TIMEOUT_SECONDS"
        - name: PROBE_TARGETS
          value: '$targets'
        volumeMounts:
        - name: probe
          mountPath: /probe
          readOnly: true
        securityContext:
          allowPrivilegeEscalation: false
          capabilities:
            drop: ["ALL"]
      volumes:
      - name: probe
        configMap:
          name: $config_map
EOF
  if ! kubectl --context "$context" --namespace "$namespace" wait --for=condition=complete "job/$name" --timeout="$PROBE_JOB_TIMEOUT" >/dev/null; then
    kubectl --context "$context" --namespace "$namespace" logs "job/$name" >&2
    return 1
  fi
  kubectl --context "$context" --namespace "$namespace" logs "job/$name"
}

control_registries=$(registry_targets allow)
control_health=$(node -e '
  const pairs=process.argv.slice(1); const out=[];
  for(const pair of pairs){const [name,dns,ip]=pair.split("|"); for(const [route,host] of [["dns",dns],["ip",ip]]) out.push({name:`${name}-health-${route}`,url:`http://${host}:8080/healthz`,expect:"allow",status:200});}
  process.stdout.write(JSON.stringify(out));
' "agents|agent-registry.$FACTORY_NAMESPACE|$agent_registry_ip" "policies|policy-registry.$FACTORY_NAMESPACE|$policy_registry_ip" "skills|skill-registry.$FACTORY_NAMESPACE|$skill_registry_ip")
control_targets=$(node -e 'const values=process.argv.slice(1).map(JSON.parse); process.stdout.write(JSON.stringify(values.flat()))' "$control_registries" "$control_health")
if ! curl --fail --silent --show-error http://localhost:8082/api/agents/agents/test/echo/v2 >/dev/null; then
  printf 'factory UI host control could not read test/echo/v2\n' >&2
  exit 1
fi
control_data=$(node -e 'const [namespace,blob]=process.argv.slice(1); process.stdout.write(JSON.stringify([{name:"blob-fixture-dns",url:`http://blobstore.${namespace}:8080/blobs/agents/test/echo/v2/agent.json`,expect:"allow",status:200,registry_auth:true},{name:"blob-fixture-ip",url:`http://${blob}:8080/blobs/agents/test/echo/v2/agent.json`,expect:"allow",status:200,registry_auth:true}]))' "$FACTORY_NAMESPACE" "$blobstore_ip")
control_targets=$(node -e 'const values=process.argv.slice(1).map(JSON.parse); process.stdout.write(JSON.stringify(values.flat()))' "$control_targets" "$control_data")
kubectl --context "$context" --namespace "$FACTORY_NAMESPACE" exec -i deployment/tool-gateway -- \
  env PROBE_HTTP_TIMEOUT_SECONDS="$PROBE_HTTP_TIMEOUT_SECONDS" PROBE_TARGETS="$control_targets" python - < scripts/registry-isolation-probe.py

apply_job "$FACTORY_NAMESPACE" "$agent_job" '        factory.open-software.dev/probe-context: agent
        factory.open-software.dev/runtime: worker' "$(denied_targets)"

kubectl --context "$context" --namespace "$DEVPOD_NAMESPACE" apply -f - >/dev/null <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: $devpod_policy
spec:
  podSelector:
    matchLabels:
      factory.open-software.dev/probe-context: devpod
  policyTypes: [Ingress, Egress]
  ingress: []
  egress:
  - ports:
    - {protocol: UDP, port: 53}
    - {protocol: TCP, port: 53}
EOF
apply_job "$DEVPOD_NAMESPACE" "$devpod_job" '        factory.open-software.dev/probe-context: devpod' "$(denied_targets)"
