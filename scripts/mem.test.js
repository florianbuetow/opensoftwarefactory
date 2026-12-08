import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { formatBytes, formatReport, summarizeMemory, vmResidentBytes } from "./mem.js";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

test("formatBytes formats MB and GB in SI units", () => {
  assert.equal(formatBytes(0), "0.0 MB");
  assert.equal(formatBytes(7_500_000), "7.5 MB");
  assert.equal(formatBytes(999_900_000), "999.9 MB");
  assert.equal(formatBytes(1_000_000_000), "1.00 GB");
  assert.equal(formatBytes(2_430_000_000), "2.43 GB");
  assert.equal(formatBytes(undefined), "-");
  assert.equal(formatBytes(-1), "-");
});

test("summarizeMemory aggregates services, system pods, and node totals", () => {
  const summaries = [
    {
      node: {
        nodeName: "opensoftwarefactory-control-plane",
        memory: {
          workingSetBytes: 2_400_000_000,
          rssBytes: 1_800_000_000,
          usageBytes: 3_600_000_000,
          availableBytes: 10_000_000_000,
        },
      },
      pods: [
        {
          podRef: { name: "openobserve-abc", namespace: "opensoftwarefactory" },
          containers: [{ name: "openobserve" }],
          memory: { workingSetBytes: 400_000_000, rssBytes: 300_000_000, usageBytes: 500_000_000 },
        },
        {
          podRef: { name: "log-collector-xyz", namespace: "opensoftwarefactory" },
          containers: [{ name: "fluent-bit" }],
          memory: { workingSetBytes: 100_000_000, rssBytes: 10_000_000, usageBytes: 105_000_000 },
        },
        {
          podRef: { name: "agent-1", namespace: "opensoftwarefactory" },
          containers: [{ name: "agent" }],
          memory: { workingSetBytes: 20_000_000, rssBytes: 15_000_000, usageBytes: 22_000_000 },
        },
        {
          podRef: { name: "agent-2", namespace: "opensoftwarefactory" },
          containers: [{ name: "agent" }],
          memory: { workingSetBytes: 30_000_000, rssBytes: 25_000_000, usageBytes: 33_000_000 },
        },
        {
          podRef: { name: "devpod-1", namespace: "opensoftwarefactory-devpods" },
          containers: [{ name: "workspace" }],
          memory: { workingSetBytes: 10_000_000, rssBytes: 8_000_000, usageBytes: 12_000_000 },
        },
        {
          podRef: { name: "coredns-1", namespace: "kube-system" },
          containers: [{ name: "coredns" }],
          memory: { workingSetBytes: 50_000_000, rssBytes: 45_000_000, usageBytes: 55_000_000 },
        },
      ],
    },
  ];

  const labels = new Map([
    ["opensoftwarefactory/log-collector-xyz", "log-collector"],
    ["opensoftwarefactory-devpods/devpod-1", "devpod"],
  ]);
  const report = summarizeMemory(summaries, ["opensoftwarefactory", "opensoftwarefactory-devpods"], labels);

  assert.deepEqual(
    report.services.map((entry) => [entry.service, entry.pods, entry.workingSet]),
    [
      ["openobserve", 1, 400_000_000],
      ["log-collector", 1, 100_000_000],
      ["agent", 2, 50_000_000],
      ["devpod", 1, 10_000_000],
    ],
  );
  assert.deepEqual(report.factory, {
    pods: 5,
    workingSet: 560_000_000,
    rss: 358_000_000,
    usage: 672_000_000,
  });
  assert.deepEqual(report.runtime, { workingSet: 1_790_000_000, rss: 1_397_000_000 });
  assert.deepEqual(report.other, {
    pods: 1,
    workingSet: 50_000_000,
    rss: 45_000_000,
  });
  assert.equal(report.node.count, 1);
  assert.equal(report.node.workingSet, 2_400_000_000);

  const output = formatReport(report, 4_948_400 * 1024);
  assert.match(output, /openobserve\s+400\.0 MB\s+300\.0 MB\s+500\.0 MB/);
  assert.match(output, /log-collector\s+100\.0 MB\s+10\.0 MB\s+105\.0 MB/);
  assert.match(output, /agent \(2\)\s+50\.0 MB\s+40\.0 MB\s+55\.0 MB/);
  assert.match(output, /devpod\s+10\.0 MB\s+8\.0 MB\s+12\.0 MB/);
  assert.match(output, /Total \(5 pods\)\s+560\.0 MB\s+358\.0 MB\s+672\.0 MB/);
  assert.match(output, /Cluster system pods \(1 pods\): 50\.0 MB working set, 45\.0 MB RSS/);
  assert.match(output, /Cluster node runtime \(kubelet, containerd\): 1\.79 GB working set, 1\.40 GB RSS/);
  assert.match(output, /Cluster node total \(1 node\): 2\.40 GB working set, 1\.80 GB RSS, 10\.00 GB available/);
  assert.match(output, /Colima VM on this Mac, shared by all its containers: 5\.07 GB resident/);
  assert.match(output, /\n\x1b\[1mTotal memory consumption: 2\.40 GB\x1b\[0m$/);
  assert.doesNotMatch(formatReport(report), /Colima VM/);
});

test("vmResidentBytes sums only Virtualization.framework virtual machines", () => {
  const ps = [
    "  51824 /opt/homebrew/bin/limactl hostagent --pidfile ha.pid",
    "4948400 /System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine",
    "",
  ].join("\n");
  assert.equal(vmResidentBytes(ps), 4_948_400 * 1024);
  assert.equal(vmResidentBytes("  100 /usr/bin/true\n"), 0);
});

test("justfile exposes the mem target in help and recipes", () => {
  const justfile = readFileSync(path.join(root, "justfile"), "utf8");
  assert.match(justfile, /"just mem" "Show real memory consumption of the running factory"/);
  assert.match(justfile, /\nmem:\n/);
  assert.match(justfile, /node scripts\/mem\.js \{\{context\}\} \{\{namespace\}\} \{\{namespace\}\}-devpods/);
});
