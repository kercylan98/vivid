import { readFile, writeFile } from 'node:fs/promises';
import { resolve, join } from 'node:path';

const directory = process.argv[2];
if (!directory) throw new Error('Usage: node scripts/publish-cluster-runtime.mjs <measurement-directory>');
const summary = JSON.parse(await readFile(join(directory, 'summary.json'), 'utf8'));
if (summary.status !== 'passed' || summary.sourceChangedDuringRun || !summary.sourceSHA256) {
  throw new Error('Measurements must have passed with a stable source fingerprint');
}
const gossip = JSON.parse(await readFile(join(directory, 'gossip.json'), 'utf8'));
const groups = {};
const add = (group, name, unit, value) => {
  const rows = groups[group] ??= [];
  let row = rows.find((item) => item.name === name);
  if (!row) rows.push(row = { name, unit, samples: [] });
  if (!Number.isFinite(value) || value < 0) throw new Error(`Invalid sample for ${name}`);
  row.samples.push(value);
};
for (const sample of gossip.samples) {
  const name = `${sample.mode} · ${sample.nodes} nodes`;
  const c = sample.counters;
  const tcpMessages = c.remoting_envelop_sent_total ?? 0;
  const tcpBytes = c.remoting_bytes_sent_total ?? 0;
  const udpMessages = c.gossip_udp_sent_total ?? 0;
  const udpBytes = c.gossip_udp_bytes_sent_total ?? 0;
  if (sample.mode === 'hybrid' && (!udpMessages || !udpBytes)) throw new Error('Missing actual UDP transmission evidence');
  add('gossip-messages', name, 'messages/s', (tcpMessages + udpMessages) / sample.seconds);
  add('gossip-bytes', name, 'B/s', (tcpBytes + udpBytes) / sample.seconds);
  add('gossip-internal', name, 'messages/s', c.messages_processed_total / sample.seconds);
  add('gossip-allocation', name, 'B/s', sample.allocated_bytes / sample.seconds);
}
const logs = {};
for (const file of ['gossip-bench.log', 'receive-bench.log', 'virtual-bench.log']) {
  const log = await readFile(join(directory, file), 'utf8');
  logs[file] = log;
  for (const line of log.split(/\r?\n/)) {
    const benchmark = line.match(/^(Benchmark\S+)-\d+\s+\d+\s/);
    if (!benchmark) continue;
    const values = {};
    for (const [, value, unit] of line.matchAll(/([\d.]+)\s+(ns\/op|B\/op|allocs\/op|wire-B\/op)/g)) values[unit] = Number(value);
    if (!Object.hasOwn(values, 'ns/op')) throw new Error(`Missing timing: ${line}`);
    const name = benchmark[1].replace(/^Benchmark/, '');
    const group = name.startsWith('Gossip') ? 'encoding' : name.startsWith('UDP') ? 'udp-codec' : name.startsWith('Receive') ? 'receive' : name.startsWith('VirtualActorRoundTripTCP') ? 'virtual-roundtrip' : name.includes('ValidationTCP') ? 'virtual-validation' : 'virtual-condition';
    add(group, name, 'ns/op', values['ns/op']);
    add(`${group}-allocations`, name, 'B/op', values['B/op']);
    add(`${group}-allocation-count`, name, 'allocs/op', values['allocs/op']);
    if (values['wire-B/op'] != null) add('encoding-size', name, 'B/op', values['wire-B/op']);
  }
}
for (const rows of Object.values(groups)) {
  for (const row of rows) if (row.samples.length !== 3) throw new Error(`Expected 3 samples for ${row.name}, got ${row.samples.length}`);
}
const result = { environment: { date: summary.finishedUtc.slice(0, 10), toolchain: summary.toolchain, platform: gossip.platform, maxProcs: summary.maxProcs },
  evidence: summary, sourceManifest: await readFile(join(directory, 'source.txt'), 'utf8'), gossip, logs, groups };
await writeFile(resolve(import.meta.dirname, '../docs/public/benchmarks/cluster-runtime.json'), `${JSON.stringify(result, null, 2)}\n`);
console.log(`Published ${Object.keys(groups).length} groups with full source and raw evidence.`);
