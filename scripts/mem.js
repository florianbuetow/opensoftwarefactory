#!/usr/bin/env node
// Measure real memory consumption of the running Open Software Factory from
// kubelet cgroup stats (/api/v1/nodes/<node>/proxy/stats/summary).
import { execFileSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const MEGABYTE = 1_000_000;
const GIGABYTE = 1_000_000_000;

export function formatBytes(bytes) {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes < 0) return "-";
  if (bytes >= GIGABYTE) return `${(bytes / GIGABYTE).toFixed(2)} GB`;
  return `${(bytes / MEGABYTE).toFixed(1)} MB`;
}

function addBytes(current, value) {
  return current + (typeof value === "number" && Number.isFinite(value) ? value : 0);
}

// Aggregate kubelet node summary payloads into per-service, factory, and node totals.
// namespaces lists every namespace whose pods belong to the factory; podLabels maps
// "<namespace>/<pod>" to the service name.
export function summarizeMemory(summaries, namespaces, podLabels = new Map()) {
  const byService = new Map();
  let factoryPods = 0;
  let factoryWorkingSet = 0;
  let factoryRss = 0;
  let factoryUsage = 0;

  let otherPods = 0;
  let otherWorkingSet = 0;
  let otherRss = 0;

  let nodeWorkingSet = 0;
  let nodeRss = 0;
  let nodeUsage = 0;
  let nodeAvailable = 0;

  for (const summary of summaries) {
    const nodeMem = summary?.node?.memory ?? {};
    nodeWorkingSet = addBytes(nodeWorkingSet, nodeMem.workingSetBytes);
    nodeRss = addBytes(nodeRss, nodeMem.rssBytes);
    nodeUsage = addBytes(nodeUsage, nodeMem.usageBytes);
    nodeAvailable = addBytes(nodeAvailable, nodeMem.availableBytes);

    for (const pod of summary?.pods ?? []) {
      const podNs = pod?.podRef?.namespace ?? "";
      const podName = pod?.podRef?.name ?? "";
      const mem = pod?.memory ?? {};
      const ws = addBytes(0, mem.workingSetBytes);
      const rss = addBytes(0, mem.rssBytes);
      const usage = addBytes(0, mem.usageBytes);

      if (namespaces.includes(podNs)) {
        factoryPods += 1;
        factoryWorkingSet += ws;
        factoryRss += rss;
        factoryUsage += usage;

        const service = podLabels.get(`${podNs}/${podName}`) || pod?.containers?.[0]?.name || podName;
        const entry = byService.get(service) ?? { service, pods: 0, workingSet: 0, rss: 0, usage: 0 };
        entry.pods += 1;
        entry.workingSet += ws;
        entry.rss += rss;
        entry.usage += usage;
        byService.set(service, entry);
      } else {
        otherPods += 1;
        otherWorkingSet += ws;
        otherRss += rss;
      }
    }
  }

  const services = [...byService.values()].sort(
    (a, b) => b.workingSet - a.workingSet || a.service.localeCompare(b.service),
  );

  return {
    services,
    factory: { pods: factoryPods, workingSet: factoryWorkingSet, rss: factoryRss, usage: factoryUsage },
    other: { pods: otherPods, workingSet: otherWorkingSet, rss: otherRss },
    node: {
      count: summaries.length,
      workingSet: nodeWorkingSet,
      rss: nodeRss,
      usage: nodeUsage,
      available: nodeAvailable,
    },
    // Kubelet, container runtime, and other node processes outside any pod.
    runtime: {
      workingSet: Math.max(0, nodeWorkingSet - factoryWorkingSet - otherWorkingSet),
      rss: Math.max(0, nodeRss - factoryRss - otherRss),
    },
  };
}

// Sum the resident memory of the virtual machines that macOS Virtualization.framework
// runs (the Colima VM), from `ps -axo rss=,command=` output. Returns 0 if there is none.
export function vmResidentBytes(psOutput) {
  let kilobytes = 0;
  for (const line of psOutput.split("\n")) {
    const match = line.match(/^\s*(\d+)\s+(.*)$/);
    if (match && match[2].includes("com.apple.Virtualization.VirtualMachine")) kilobytes += Number(match[1]);
  }
  return kilobytes * 1024;
}

export function formatReport(report, vmBytes = 0) {
  const nameWidth = Math.max(
    "SERVICE".length,
    ...report.services.map((entry) => (entry.pods > 1 ? `${entry.service} (${entry.pods})` : entry.service).length),
  );
  const colWidth = 12;
  const header =
    `  ${"SERVICE".padEnd(nameWidth)}  ${"WORKING SET".padStart(colWidth)}  ${"RSS".padStart(colWidth)}  ${"TOTAL USAGE".padStart(colWidth)}`;
  const divider = `  ${"-".repeat(nameWidth + colWidth * 3 + 6)}`;

  const lines = [header, divider];
  for (const entry of report.services) {
    const label = entry.pods > 1 ? `${entry.service} (${entry.pods})` : entry.service;
    lines.push(
      `  ${label.padEnd(nameWidth)}  ${formatBytes(entry.workingSet).padStart(colWidth)}  ${formatBytes(entry.rss).padStart(colWidth)}  ${formatBytes(entry.usage).padStart(colWidth)}`,
    );
  }
  lines.push(divider);
  const totalLabel = `Total (${report.factory.pods} pods)`;
  lines.push(
    `  ${totalLabel.padEnd(nameWidth)}  ${formatBytes(report.factory.workingSet).padStart(colWidth)}  ${formatBytes(report.factory.rss).padStart(colWidth)}  ${formatBytes(report.factory.usage).padStart(colWidth)}`,
  );
  lines.push("");
  lines.push(
    `  Cluster system pods (${report.other.pods} pods): ${formatBytes(report.other.workingSet)} working set, ${formatBytes(report.other.rss)} RSS`,
  );
  lines.push(
    `  Cluster node runtime (kubelet, containerd): ${formatBytes(report.runtime.workingSet)} working set, ${formatBytes(report.runtime.rss)} RSS`,
  );
  lines.push(
    `  Cluster node total (${report.node.count} ${report.node.count === 1 ? "node" : "nodes"}): ${formatBytes(report.node.workingSet)} working set, ${formatBytes(report.node.rss)} RSS, ${formatBytes(report.node.available)} available`,
  );
  if (vmBytes > 0) {
    lines.push(`  Colima VM on this Mac, shared by all its containers: ${formatBytes(vmBytes)} resident`);
  }
  lines.push("");
  lines.push(`\x1b[1mTotal memory consumption: ${formatBytes(report.node.workingSet)}\x1b[0m`);
  return lines.join("\n");
}

function kubectl(context, args) {
  return execFileSync("kubectl", ["--context", context, ...args], {
    encoding: "utf8",
    maxBuffer: 32 * 1024 * 1024,
  });
}

function fetchPodLabels(context, namespaces) {
  const labels = new Map();
  for (const namespace of namespaces) {
    const raw = kubectl(context, ["--namespace", namespace, "get", "pods", "-o", "json"]);
    for (const item of JSON.parse(raw)?.items ?? []) {
      const name = item?.metadata?.name;
      const app = item?.metadata?.labels?.["app.kubernetes.io/name"] || item?.metadata?.labels?.app;
      if (name && app) labels.set(`${namespace}/${name}`, app);
    }
  }
  return labels;
}

function main() {
  const [context, ...namespaces] = process.argv.slice(2);
  if (!context || namespaces.length === 0) {
    process.stderr.write("Usage: node scripts/mem.js <kubectl-context> <namespace>...\n");
    process.exit(1);
  }

  const nodeNames = kubectl(context, ["get", "nodes", "-o", "jsonpath={.items[*].metadata.name}"])
    .trim()
    .split(/\s+/)
    .filter(Boolean);
  if (nodeNames.length === 0) {
    process.stderr.write(`No nodes found in context ${context}\n`);
    process.exit(1);
  }

  const podLabels = fetchPodLabels(context, namespaces);
  const summaries = nodeNames.map((node) =>
    JSON.parse(kubectl(context, ["get", "--raw", `/api/v1/nodes/${encodeURIComponent(node)}/proxy/stats/summary`])),
  );

  const report = summarizeMemory(summaries, namespaces, podLabels);
  const vmBytes = vmResidentBytes(execFileSync("ps", ["-axo", "rss=,command="], { encoding: "utf8" }));
  process.stdout.write(`${formatReport(report, vmBytes)}\n`);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main();
