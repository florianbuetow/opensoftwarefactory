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

  const runtimeWorkingSet = Math.max(0, nodeWorkingSet - factoryWorkingSet - otherWorkingSet);
  const runtimeRss = Math.max(0, nodeRss - factoryRss - otherRss);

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
      workingSet: runtimeWorkingSet,
      rss: runtimeRss,
    },
    // Combined KIND cluster overhead (Kubernetes system pods + node runtime).
    kind: {
      pods: otherPods,
      workingSet: otherWorkingSet + runtimeWorkingSet,
      rss: otherRss + runtimeRss,
    },
  };
}

const DOCKER_UNITS = {
  B: 1,
  kB: 1_000,
  KB: 1_000,
  KiB: 1024,
  MB: 1_000 ** 2,
  MiB: 1024 ** 2,
  GB: 1_000 ** 3,
  GiB: 1024 ** 3,
  TB: 1_000 ** 4,
  TiB: 1024 ** 4,
};

export function parseDockerBytes(text) {
  const match = String(text ?? "").trim().match(/^(\d+(?:\.\d+)?)\s*([a-zA-Z]+)$/);
  if (!match) return 0;
  const multiplier = DOCKER_UNITS[match[2]];
  return multiplier ? Math.round(Number(match[1]) * multiplier) : 0;
}

// Parse `docker stats --no-stream --format "{{.Name}}\t{{.MemUsage}}"` and return
// containers that do not belong to this factory cluster.
export function parseOtherContainers(statsOutput, clusterNodes = []) {
  const excluded = new Set(clusterNodes);
  const containers = [];
  for (const line of statsOutput.split("\n")) {
    const [name, usage] = line.split("\t");
    if (!name || !usage || excluded.has(name.trim())) continue;
    const used = usage.split("/")[0];
    containers.push({ name: name.trim(), bytes: parseDockerBytes(used) });
  }
  return containers.sort((a, b) => b.bytes - a.bytes || a.name.localeCompare(b.name));
}

// Parse Linux /proc/meminfo (in kB) and return total, available, and active bytes.
export function parseProcMeminfo(output) {
  let totalKb = 0;
  let availableKb = 0;
  for (const line of output.split("\n")) {
    const match = line.match(/^(MemTotal|MemAvailable):\s+(\d+)\s+kB$/);
    if (!match) continue;
    if (match[1] === "MemTotal") totalKb = Number(match[2]);
    if (match[1] === "MemAvailable") availableKb = Number(match[2]);
  }
  const total = totalKb * 1024;
  const available = availableKb * 1024;
  return { total, available, active: Math.max(0, total - available) };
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

function plural(count, singular, pluralForm = `${singular}s`) {
  return `${count} ${count === 1 ? singular : pluralForm}`;
}

export function formatReport(report, vmBytes = 0, otherContainers = [], vmActiveBytes = 0) {
  const servicesLabel = `Services (${plural(report.factory.pods, "pod")})`;
  const nameWidth = Math.max(
    "SERVICE".length,
    servicesLabel.length,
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
  lines.push(
    `  ${servicesLabel.padEnd(nameWidth)}  ${formatBytes(report.factory.workingSet).padStart(colWidth)}  ${formatBytes(report.factory.rss).padStart(colWidth)}  ${formatBytes(report.factory.usage).padStart(colWidth)}`,
  );

  const kindWorkingSet = report.kind?.workingSet ?? report.other.workingSet + report.runtime.workingSet;
  const labelWidth = 28;
  const memWidth = 10;
  const row = (label, bytes, details) =>
    `  ${label.padEnd(labelWidth)}  ${formatBytes(bytes).padStart(memWidth)}  ${details}`;
  const breakdownDivider = `  ${"-".repeat(labelWidth + memWidth + 40)}`;

  lines.push("");
  lines.push(`  ${"BREAKDOWN".padEnd(labelWidth)}  ${"MEMORY".padStart(memWidth)}  DETAILS`);
  lines.push(breakdownDivider);
  lines.push(
    row("Factory services", report.factory.workingSet, `${plural(report.factory.pods, "pod")} (${formatBytes(report.factory.rss)} RSS)`),
  );
  lines.push(
    row(
      "KIND cluster overhead",
      kindWorkingSet,
      `${plural(report.other.pods, "system pod")} (${formatBytes(report.other.workingSet)}) + node runtime (${formatBytes(report.runtime.workingSet)})`,
    ),
  );
  lines.push(breakdownDivider);

  const nodeDetails = `${formatBytes(report.node.rss)} RSS, ${formatBytes(report.node.available)} available`;
  if (vmBytes > 0) {
    const otherBytes = otherContainers.reduce((sum, entry) => sum + entry.bytes, 0);
    const activeBase = vmActiveBytes > 0 ? vmActiveBytes : vmBytes;
    const colimaOverhead = Math.max(0, activeBase - report.node.workingSet - otherBytes);
    const factoryTotal = report.node.workingSet + colimaOverhead;
    lines.push(row(`Factory + KIND (${plural(report.node.count, "node")})`, report.node.workingSet, nodeDetails));
    lines.push(
      row(
        "Colima VM overhead",
        colimaOverhead,
        vmActiveBytes > 0 ? "Linux kernel, dockerd (active)" : "Linux kernel, dockerd, guest page cache",
      ),
    );
    lines.push(breakdownDivider);
    lines.push(
      `\x1b[1m${row("Total memory consumption", factoryTotal, vmActiveBytes > 0 ? "Factory + KIND + Colima VM (active)" : "Factory + KIND + Colima VM")}\x1b[0m`,
    );
    if (vmActiveBytes > 0) {
      lines.push(row("Colima VM on macOS", vmBytes, "resident, incl. reclaimable cache"));
    }
    if (otherContainers.length > 0) {
      lines.push(
        row(
          "Other Colima containers",
          otherBytes,
          `${plural(otherContainers.length, "container")}, excluded`,
        ),
      );
    }
  } else {
    lines.push(`\x1b[1m${row("Total memory consumption", report.node.workingSet, `Factory + KIND (${plural(report.node.count, "node")})`)}\x1b[0m`);
  }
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
  const vmActiveBytes =
    vmBytes > 0
      ? parseProcMeminfo(execFileSync("colima", ["ssh", "--", "cat", "/proc/meminfo"], { encoding: "utf8" })).active
      : 0;
  const otherContainers =
    vmBytes > 0
      ? parseOtherContainers(
          execFileSync("docker", ["stats", "--no-stream", "--format", "{{.Name}}\t{{.MemUsage}}"], {
            encoding: "utf8",
          }),
          nodeNames,
        )
      : [];
  process.stdout.write(`${formatReport(report, vmBytes, otherContainers, vmActiveBytes)}\n`);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main();
