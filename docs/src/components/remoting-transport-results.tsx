'use client';

import { useEffect, useState } from 'react';

type Resource = { seconds: number; heap_alloc_bytes: number; goroutines: number; endpoint_pending_envelopes: number };
type Scenario = {
  name: string; sample: number; flows: number; targets_per_direction: number; bidirectional: boolean; flow_payload_bytes: number[];
  seconds: number; attempted: number; confirmed: number; unknown: number; send_failed: number; admission_rejected: number;
  confirmed_per_second: number; rtt_p50_nanoseconds: number; rtt_p95_nanoseconds: number; rtt_p99_nanoseconds: number;
  payload_results: { bytes: number; count: number; p50_nanoseconds: number; p95_nanoseconds: number; p99_nanoseconds: number }[];
  resources: Resource[];
};
type Profile = {
  id: string;
  evidence: { sourceSHA256: string; toolchain: string; finishedUtc: string; processCpuSeconds: number; processWallSeconds: number; peakWorkingSetBytes: number };
  report: { platform: string; max_procs: number; requested_seconds_per_sample: number; samples_per_scenario: number; scenarios: Scenario[] };
};
type Results = { environment: { cpu: string }; profiles: Profile[]; samples_download: string };
const format = (n: number | undefined) => n == null ? '—' : n.toLocaleString('en-US', { maximumFractionDigits: 3 });

// 同份报告驱动图表与全样本表格；逐流 RTT 保留在 JSON，不展开百万条文本节点。
export function RemotingTransportResults({ locale = 'en' }: { locale?: 'en' | 'zh' }) {
  const zh = locale === 'zh';
  const [data, setData] = useState<Results>();
  const [failed, setFailed] = useState(false);
  const [profileIndex, setProfileIndex] = useState(0);
  const [scenarioIndex, setScenarioIndex] = useState(0);
  const [sampleIndex, setSampleIndex] = useState(0);
  const dataPath = `${process.env.NEXT_PUBLIC_BASE_PATH ?? ''}/benchmarks/remoting-transport.json`;
  useEffect(() => {
    const controller = new AbortController();
    fetch(dataPath, { signal: controller.signal }).then((response) => {
      if (!response.ok) throw new Error('transport results unavailable');
      return response.json() as Promise<Results>;
    }).then(setData).catch(() => { if (!controller.signal.aborted) setFailed(true); });
    return () => controller.abort();
  }, [dataPath]);
  if (!data) return <p className="text-sm text-fd-muted-foreground">{failed ? zh ? '数据加载失败，请查看 JSON。' : 'Could not load measurements; open the JSON.' : zh ? '正在加载实测数据…' : 'Loading measurements…'} <a href={dataPath}>JSON</a></p>;
  const profile = data.profiles[profileIndex];
  const names = [...new Set(profile.report.scenarios.map((item) => item.name))];
  const samples = profile.report.scenarios.filter((item) => item.name === (names[scenarioIndex] ?? names[0]));
  const selected = samples[sampleIndex] ?? samples[0];
  const labels: Record<string, string> = zh ? { 'small-distributed': '64 B · 分散目标', 'medium-distributed': '4 KiB · 分散目标', 'large-distributed': '64 KiB · 分散目标', 'mixed-distributed': '64 B / 64 KiB · 混合', 'small-concentrated': '64 B · 集中目标', 'small-bidirectional': '64 B · 双向' } : {};
  const name = (value: string) => labels[value] ?? value;
  const maxRate = Math.max(1, ...samples.map((sample) => sample.confirmed_per_second));
  return <figure className="my-6 space-y-4">
    <figcaption className="text-sm text-fd-muted-foreground">{data.environment.cpu}; {profile.report.platform}; GOMAXPROCS={profile.report.max_procs}. {profile.report.samples_per_scenario} {zh ? '次采样，每次目标持续 ' : 'samples, requested duration each: '}{profile.report.requested_seconds_per_sample} s.</figcaption>
    <div className="flex flex-wrap gap-3 text-sm">
      <label>{zh ? '配置 ' : 'Profile '}<select className="rounded border border-fd-border bg-fd-background p-2" value={profileIndex} onChange={(event) => { setProfileIndex(Number(event.target.value)); setScenarioIndex(0); setSampleIndex(0); }}>{data.profiles.map((item, index) => <option key={item.id} value={index}>{item.id}</option>)}</select></label>
      <label>{zh ? '场景 ' : 'Scenario '}<select className="rounded border border-fd-border bg-fd-background p-2" value={scenarioIndex} onChange={(event) => { setScenarioIndex(Number(event.target.value)); setSampleIndex(0); }}>{names.map((item, index) => <option key={item} value={index}>{name(item)}</option>)}</select></label>
      <label>{zh ? '资源样本 ' : 'Resource sample '}<select className="rounded border border-fd-border bg-fd-background p-2" value={sampleIndex} onChange={(event) => setSampleIndex(Number(event.target.value))}>{samples.map((item, index) => <option key={item.sample} value={index}>{item.sample + 1}</option>)}</select></label>
    </div>
    <p className="text-sm">{selected.flows} {zh ? '条闭环流，每方向 ' : 'closed-loop flows, '}{selected.targets_per_direction} {zh ? '个目标；' : 'targets per direction; '}{selected.bidirectional ? zh ? '双向发起请求。' : 'requests in both directions.' : zh ? '单向请求、反向应答。' : 'one request direction with replies.'} {zh ? '每流至多一个在途请求。' : 'At most one request is in flight per flow.'}</p>
    <svg role="img" aria-label={zh ? '逐次确认往返数每秒，完整值见表格' : 'Confirmed round trips per second for every sample; full values follow'} viewBox={`0 0 720 ${samples.length * 36 + 25}`} className="w-full text-fd-foreground">{samples.map((sample, index) => <g key={sample.sample}><text x={5} y={28 + index * 36} fontSize={12} fill="currentColor">{zh ? '样本 ' : 'Sample '}{sample.sample + 1}</text><rect x={100} y={12 + index * 36} height={23} width={sample.confirmed_per_second / maxRate * 490} fill="#3b82f6" rx={3} /><text x={108 + sample.confirmed_per_second / maxRate * 490} y={28 + index * 36} fontSize={12} fill="currentColor">{format(sample.confirmed_per_second)}/s</text></g>)}</svg>
    <div className="overflow-x-auto"><table className="min-w-[850px] text-sm"><thead><tr>{(zh ? ['场景 / 样本', '秒', '请求', '确认', '未知', '发送失败', '准入拒绝', '确认/s', 'RTT P50 ms', 'P95 ms', 'P99 ms'] : ['Scenario / sample', 'Seconds', 'Attempts', 'Confirmed', 'Unknown', 'Send failures', 'Rejected', 'Confirmed/s', 'RTT P50 ms', 'P95 ms', 'P99 ms']).map((label) => <th key={label}>{label}</th>)}</tr></thead><tbody>{profile.report.scenarios.map((sample) => <tr key={`${sample.name}/${sample.sample}`}><td>{name(sample.name)} / {sample.sample + 1}</td><td>{format(sample.seconds)}</td><td>{sample.attempted}</td><td>{sample.confirmed}</td><td>{sample.unknown}</td><td>{sample.send_failed}</td><td>{sample.admission_rejected}</td><td>{format(sample.confirmed_per_second)}</td><td>{format(sample.rtt_p50_nanoseconds / 1e6)}</td><td>{format(sample.rtt_p95_nanoseconds / 1e6)}</td><td>{format(sample.rtt_p99_nanoseconds / 1e6)}</td></tr>)}</tbody></table></div>
    <TransportResources samples={selected.resources} zh={zh} />
    <PayloadResults sample={selected} zh={zh} />
    <details><summary>{zh ? '所选样本的全部资源采样' : 'All resource observations for the selected sample'}</summary><div className="overflow-x-auto"><table className="text-sm"><thead><tr>{(zh ? ['秒', '堆 MiB', 'goroutine', '端点待发信封'] : ['Seconds', 'Heap MiB', 'Goroutines', 'Endpoint pending envelopes']).map((label) => <th key={label}>{label}</th>)}</tr></thead><tbody>{selected.resources.map((resource, index) => <tr key={index}><td>{format(resource.seconds)}</td><td>{format(resource.heap_alloc_bytes / 2 ** 20)}</td><td>{resource.goroutines}</td><td>{resource.endpoint_pending_envelopes}</td></tr>)}</tbody></table></div></details>
    <p className="text-sm text-fd-muted-foreground">{zh ? '整测试进程 CPU 秒 / 墙钟秒：' : 'Whole test process CPU seconds / wall seconds: '}{format(profile.evidence.processCpuSeconds)} / {format(profile.evidence.processWallSeconds)}; {zh ? '采样峰值工作集 MiB：' : 'sampled peak working set, MiB: '}{format(profile.evidence.peakWorkingSetBytes / 2 ** 20)}. {zh ? '包含准备、预热和清理，不含编译，不能归因于单个场景或连接。' : 'Includes setup, warmup and cleanup, excluding compilation; it cannot be attributed to one scenario or connection.'}</p>
    <p className="text-sm text-fd-muted-foreground">{zh ? '堆为未主动 GC 的自然采样；队列只统计端点待发信封，不含尚未到达端点的入口消息。分位数仅描述各次已确认请求，未知单列；未平均多次 P99，也不表示部署保证。' : 'Heap is sampled without forced GC. Queues count endpoint pending envelopes, excluding earlier ingress. Percentiles describe confirmed requests in each sample, with unknowns counted separately. P99 values are not averaged across runs and are not deployment guarantees.'}</p>
    <p className="break-words text-sm text-fd-muted-foreground">{profile.evidence.toolchain}; {profile.evidence.finishedUtc}; SHA256: <code>{profile.evidence.sourceSHA256}</code><br /><a href={dataPath}>{zh ? '报告与派生指标（JSON）' : 'Report and derived measurements (JSON)'}</a> · <a href={`${process.env.NEXT_PUBLIC_BASE_PATH ?? ''}/benchmarks/${data.samples_download}`}>{zh ? '全部原始 RTT 与资源样本（gzip JSON）' : 'All original RTT and resource samples (gzip JSON)'}</a></p>
  </figure>;
}

function PayloadResults({ sample, zh }: { sample: Scenario; zh: boolean }) {
  const groups = sample.payload_results;
  return <div className="overflow-x-auto"><table className="text-sm"><caption>{zh ? '所选样本按负载大小分组的确认 RTT' : 'Confirmed RTT by payload size for the selected sample'}</caption><thead><tr>{(zh ? ['负载字节', '确认样本数', 'P50 ms', 'P95 ms', 'P99 ms'] : ['Payload bytes', 'Confirmed samples', 'P50 ms', 'P95 ms', 'P99 ms']).map((label) => <th key={label}>{label}</th>)}</tr></thead><tbody>{groups.map((group) => <tr key={group.bytes}><td>{group.bytes}</td><td>{group.count}</td><td>{format(group.p50_nanoseconds / 1e6)}</td><td>{format(group.p95_nanoseconds / 1e6)}</td><td>{format(group.p99_nanoseconds / 1e6)}</td></tr>)}</tbody></table></div>;
}

function TransportResources({ samples, zh }: { samples: Resource[]; zh: boolean }) {
  const maxTime = Math.max(1, ...samples.map((sample) => sample.seconds));
  const lines = [{ label: zh ? '堆 MiB' : 'Heap MiB', color: '#059669', value: (sample: Resource) => sample.heap_alloc_bytes / 2 ** 20 }, { label: zh ? '端点待发信封' : 'Endpoint pending envelopes', color: '#d97706', value: (sample: Resource) => sample.endpoint_pending_envelopes }];
  return <div className="grid gap-3 md:grid-cols-2">{lines.map((line) => {
    const max = Math.max(1, ...samples.map(line.value));
    return <div key={line.label} className="rounded border border-fd-border p-3 text-xs"><p>{line.label} · {zh ? '纵轴上限 ' : 'Y maximum: '}{format(max)} · {zh ? '横轴秒 ' : 'X seconds: '}0–{format(maxTime)}</p><svg viewBox="0 0 480 180" role="img" aria-label={line.label} className="w-full text-fd-foreground"><path d="M10 10V165H470" fill="none" stroke="currentColor" opacity={0.3} /><polyline points={samples.map((sample) => `${10 + sample.seconds / maxTime * 460},${165 - line.value(sample) / max * 150}`).join(' ')} fill="none" stroke={line.color} strokeWidth={2} /></svg></div>;
  })}</div>;
}
