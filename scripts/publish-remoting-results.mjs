import { readFile, writeFile } from 'node:fs/promises';
import { createHash } from 'node:crypto';
import { gzipSync } from 'node:zlib';
import { resolve, join } from 'node:path';

// 从验收脚本的原始证据生成公开图表数据，保留全部样本，不平均分位数。
const directories = process.argv.slice(2);
if (directories.length !== 2) {
  throw new Error('Usage: node scripts/publish-remoting-results.mjs <single-directory> <four-directory>');
}
const destination = resolve(import.meta.dirname, '../docs/public/benchmarks');
const existing = JSON.parse(await readFile(join(destination, 'remoting-transport.json'), 'utf8'));
const digest = (bytes) => createHash('sha256').update(bytes).digest('hex');
const percentile = (values, p) => values[Math.floor((values.length - 1) * p / 100)];
const profiles = [];
for (const [index, directory] of directories.entries()) {
  const evidence = JSON.parse(await readFile(join(directory, 'summary.json'), 'utf8'));
  const report = JSON.parse(await readFile(join(directory, 'transport-report.json'), 'utf8'));
  if (evidence.status !== 'passed' || evidence.sourceChangedDuringRun || !evidence.sourceSHA256) {
    throw new Error(`Invalid evidence in ${directory}`);
  }
  const connections = index === 0 ? 1 : 4;
  if (report.options.ConnectionsPerAddress !== connections ||
      report.scenarios.length !== report.samples_per_scenario * 6) {
    throw new Error(`Wrong connection profile or missing scenarios in ${directory}`);
  }
  for (const scenario of report.scenarios) {
    const values = scenario.flows_results.flatMap((flow) => flow.rtt_nanoseconds).sort((a, b) => a - b);
    if (scenario.unknown || scenario.invalid || scenario.target_order_errors ||
        values.length !== scenario.confirmed || !values.length || scenario.attempted !== scenario.confirmed) {
      throw new Error(`Failed model audit in ${scenario.name}`);
    }
    for (const p of [50, 95, 99]) {
      if (scenario[`rtt_p${p}_nanoseconds`] !== percentile(values, p)) {
        throw new Error(`RTT percentile does not match raw samples in ${scenario.name}`);
      }
    }
    if (scenario.flows_results.length !== scenario.flows || scenario.flow_payload_bytes.length !== scenario.flows) {
      throw new Error(`Incomplete flow evidence in ${scenario.name}`);
    }
  }
  profiles.push({ id: index === 0 ? 'single' : 'four', evidence, report });
}
if (profiles[0].evidence.sourceSHA256 !== profiles[1].evidence.sourceSHA256 ||
    profiles[0].report.platform !== profiles[1].report.platform ||
    profiles[0].report.max_procs !== profiles[1].report.max_procs ||
    profiles[0].report.requested_seconds_per_sample !== profiles[1].report.requested_seconds_per_sample ||
    profiles[0].report.samples_per_scenario !== profiles[1].report.samples_per_scenario) {
  throw new Error('Profiles must measure the same sources and workload settings');
}
const raw = Buffer.from(`${JSON.stringify({ profiles })}\n`);
const compressed = gzipSync(raw);
const summaryProfiles = profiles.map((profile) => ({
  ...profile,
  report: {
    ...profile.report,
    scenarios: profile.report.scenarios.map((scenario) => {
      const sizes = new Map();
      const flows = scenario.flows_results.map((flow) => {
        // 流编号从 1 开始，与夹具保存的 payload 列表对应。
        const size = scenario.flow_payload_bytes[flow.flow - 1];
        if (size == null) throw new Error('Missing flow payload size');
        const values = sizes.get(size) ?? [];
        for (const value of flow.rtt_nanoseconds) values.push(value);
        sizes.set(size, values);
        const { rtt_nanoseconds, ...counts } = flow;
        return { ...counts, rtt_sample_count: rtt_nanoseconds.length };
      });
      return {
        ...scenario,
        flows_results: flows,
        payload_results: [...sizes].sort(([a], [b]) => a - b).map(([bytes, values]) => {
          values.sort((a, b) => a - b);
          return { bytes, count: values.length, p50_nanoseconds: percentile(values, 50),
            p95_nanoseconds: percentile(values, 95), p99_nanoseconds: percentile(values, 99) };
        }),
      };
    }),
  },
}));
const result = {
  ...existing,
  environment: { ...existing.environment, date: profiles[1].evidence.finishedUtc.slice(0, 10) },
  samples_sha256: digest(compressed),
  samples_uncompressed_sha256: digest(raw),
  profiles: summaryProfiles,
};
await writeFile(join(destination, existing.samples_download), compressed);
await writeFile(join(destination, 'remoting-transport.json'), `${JSON.stringify(result, null, 2)}\n`);
console.log(`Published ${profiles.length} profiles from matching verified sources; ${compressed.length} compressed bytes.`);
