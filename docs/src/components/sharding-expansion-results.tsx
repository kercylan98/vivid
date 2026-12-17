'use client';

import { useState } from 'react';
import data from '../../public/benchmarks/sharding-expansion.json';

type Series = { shard: number; kind: string; attempted: number; confirmed: number; unknown: number; failed: number; read_checks: number; latency_nanoseconds: number[]; max_confirmation_gap_seconds: number };
type Report = {
  duration_seconds: number; requested_seconds: number; shards: number; actors: number; rate_interval_ms: number; value_bytes: number; state_padding_bytes: number;
  phases: { name: string; seconds: number; started_seconds: number; series: Series[] }[];
  resources: { seconds: number; phase: string; heap_alloc_bytes: number; goroutines: number; wal_bytes: number; in_flight: number; peak_in_flight: number; queued_operations: number | null; pending_executions: number | null; observed_replicas: number; expected_replicas: number }[];
  actions: { name: string; shard: number; seconds: number; outcome: string; phase: string }[];
  restarts: number; completed_replacements: number; drained_hosts: number; cold_client_verified: boolean; audited_records: number; audited_actors: number;
};

const report = data.report as Report;
const number = (value: number) => value.toLocaleString('en-US', { maximumFractionDigits: 3 });
const median = (values: number[]) => {
  const sorted = [...values].sort((a, b) => a - b);
  const middle = sorted.length >> 1;
  return sorted.length ? sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2 : 0;
};

// 所有阶段、资源曲线和完整样本均读取同一份实测报告。
export function ShardingExpansionResults({ locale = 'en' }: { locale?: 'en' | 'zh' }) {
  const zh = locale === 'zh';
  const [phaseIndex, setPhaseIndex] = useState(0);
  const [measure, setMeasure] = useState('latency');
  const phase = report.phases[phaseIndex];
  const labels: Record<string, string> = zh ? {
    baseline: '初始负载', replacement_declared: '替换意图已提交', source_restarted: '原副本重启', replicas_replaced: '副本已替换', host_drained: '宿主已排空', replicas_restarted: '新副本重启', steady: '持续处理',
    shared_store_write: '共享存储更新', actor_state_save: 'Actor 状态保存', ownership_check: '归属复核',
  } : {};
  const name = (key: string) => labels[key] ?? key;
  const values = phase.series.map((series) => measure === 'latency' ? median(series.latency_nanoseconds) / 1e6 : series.confirmed / phase.seconds);
  const max = Math.max(1, ...values);
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  return <figure className="my-6 space-y-5">
    <figcaption className="text-sm text-fd-muted-foreground">
      {data.environment.cpu}; {data.environment.platform}; GOMAXPROCS={data.evidence.maxProcs}.<br />
      {report.shards} {zh ? '片、' : 'shards, '}{report.actors} Actors; {report.value_bytes} B {zh ? '共享值、' : 'shared values, '}{report.state_padding_bytes} B {zh ? '状态填充。' : 'state padding. '}
      {zh ? '实际持续 ' : 'Actual duration: '}{number(report.duration_seconds)} s; {zh ? '每条独立负载在完成后等待 ' : 'Each independent lane waits after completion: '}{report.rate_interval_ms} ms.
    </figcaption>
    <div className="flex flex-wrap gap-3 text-sm">
      <label>{zh ? '阶段 ' : 'Phase '}<select className="rounded border border-fd-border bg-fd-background p-2" value={phaseIndex} onChange={(event) => setPhaseIndex(Number(event.target.value))}>
        {report.phases.map((item, i) => <option key={item.name} value={i}>{name(item.name)}</option>)}
      </select></label>
      <label>{zh ? '指标 ' : 'Measure '}<select className="rounded border border-fd-border bg-fd-background p-2" value={measure} onChange={(event) => setMeasure(event.target.value)}>
        <option value="latency">{zh ? '原请求中位耗时 ms' : 'Median original request time, ms'}</option>
        <option value="rate">{zh ? '阶段确认数/秒' : 'Confirmed / phase second'}</option>
      </select></label>
    </div>
    <div className="overflow-x-auto"><svg role="img" aria-label={zh ? '扩容各阶段逐片请求指标，完整数值见表格' : 'Per-shard expansion request measurements; full values follow'} viewBox={`0 0 900 ${50 + phase.series.length * 34}`} className="w-full min-w-[650px] text-fd-foreground">
      {phase.series.map((series, i) => <g key={`${series.shard}/${series.kind}`}>
        <text x={5} y={32 + i * 34} fontSize={12} fill="currentColor">{series.shard} · {name(series.kind)}</text>
        <rect x={250} y={16 + i * 34} width={values[i] / max * 525} height={22} rx={3} fill={['#3b82f6', '#d97706', '#059669'][i % 3]} />
        <text x={258 + values[i] / max * 525} y={32 + i * 34} fontSize={12} fill="currentColor">{number(values[i])}</text>
      </g>)}
    </svg></div>
    <div className="overflow-x-auto"><table className="min-w-[850px] text-sm">
      <thead><tr>{(zh ? ['片/操作', '请求', '确认', '未知', '失败', '核对', '中位 ms', '最大 ms', '最长确认间隔 s'] : ['Shard / operation', 'Attempts', 'Confirmed', 'Unknown', 'Failed', 'Read checks', 'Median ms', 'Max ms', 'Max confirmation gap, s']).map((label) => <th key={label}>{label}</th>)}</tr></thead>
      <tbody>{phase.series.map((series) => <tr key={`${series.shard}/${series.kind}`}>
        <td>{series.shard} · {name(series.kind)}</td><td>{series.attempted}</td><td>{series.confirmed}</td><td>{series.unknown}</td><td>{series.failed}</td><td>{series.read_checks}</td><td>{number(median(series.latency_nanoseconds) / 1e6)}</td><td>{series.latency_nanoseconds.length ? number(Math.max(...series.latency_nanoseconds) / 1e6) : '—'}</td><td>{number(series.max_confirmation_gap_seconds)}</td>
      </tr>)}</tbody>
    </table></div>
    <details><summary>{zh ? '当前阶段全部原请求样本（ms）' : 'All original request samples for this phase (ms)'}</summary>
      {phase.series.map((series) => <p className="break-words font-mono text-xs" key={`${series.shard}/${series.kind}`}>{series.shard}/{series.kind}: {series.latency_nanoseconds.map((n) => number(n / 1e6)).join(', ')}</p>)}
    </details>
    <ResourceChart zh={zh} samples={report.resources} />
    <details><summary>{zh ? '全部资源采样与管理动作' : 'All resource samples and management actions'}</summary>
      <div className="overflow-x-auto"><table className="min-w-[800px] text-sm"><thead><tr>{(zh ? ['秒', '阶段', '堆 MiB', 'goroutine', 'WAL MiB', '在途', '峰值在途', '观测副本', '排队', '待确认写入'] : ['Seconds', 'Phase', 'Heap MiB', 'Goroutines', 'WAL MiB', 'In flight', 'Peak in flight', 'Observed replicas', 'Queued', 'Pending writes']).map((label) => <th key={label}>{label}</th>)}</tr></thead>
        <tbody>{report.resources.map((sample, i) => <tr key={i}><td>{number(sample.seconds)}</td><td>{name(sample.phase)}</td><td>{number(sample.heap_alloc_bytes / 2 ** 20)}</td><td>{sample.goroutines}</td><td>{number(sample.wal_bytes / 2 ** 20)}</td><td>{sample.in_flight}</td><td>{sample.peak_in_flight}</td><td>{sample.observed_replicas}/{sample.expected_replicas}</td><td>{sample.queued_operations ?? '—'}</td><td>{sample.pending_executions ?? '—'}</td></tr>)}</tbody>
      </table></div>
      <div className="overflow-x-auto"><table className="text-sm"><thead><tr>{(zh ? ['动作', '片', '耗时 s', '结果', '阶段'] : ['Action', 'Shard', 'Duration, s', 'Outcome', 'Phase']).map((label) => <th key={label}>{label}</th>)}</tr></thead><tbody>{report.actions.map((action, i) => <tr key={i}><td>{action.name}</td><td>{action.shard}</td><td>{number(action.seconds)}</td><td>{action.outcome}</td><td>{name(action.phase)}</td></tr>)}</tbody></table></div>
    </details>
    <p className="text-sm text-fd-muted-foreground">{zh ? '自然堆采样，未主动 GC；队列为局部副本采样，不是全群业务积压，观测不完整时显示 —。最长确认间隔只计已完成的相邻成功区间，包含故障、恢复与限速等待，不含结束时尚无新确认的尾段，不是单请求延迟保证。' : 'Heap is sampled without forced GC. Queues are local replica samples, not global business backlog; incomplete samples show —. Confirmation gaps cover completed intervals between successes, including faults, recovery and pacing; they exclude the unfinished tail and are not single-request latency guarantees.'}</p>
    <p className="break-words text-sm text-fd-muted-foreground">{data.evidence.toolchain}; {data.evidence.finishedUtc}; SHA256: <code>{data.evidence.sourceSHA256}</code><br /><a href={`${basePath}/benchmarks/sharding-expansion.json`}>{zh ? '完整报告、原始样本与验收证据（JSON）' : 'Full report, original samples and evidence (JSON)'}</a></p>
  </figure>;
}

function ResourceChart({ samples, zh }: { samples: Report['resources']; zh: boolean }) {
  const maxTime = Math.max(1, ...samples.map((sample) => sample.seconds));
  const maxHeap = Math.max(1, ...samples.map((sample) => sample.heap_alloc_bytes / 2 ** 20));
  const maxWAL = Math.max(1, ...samples.map((sample) => sample.wal_bytes / 2 ** 20));
  const lines = [{ label: zh ? '堆 MiB' : 'Heap MiB', max: maxHeap, color: '#3b82f6', value: (sample: Report['resources'][number]) => sample.heap_alloc_bytes / 2 ** 20 }, { label: 'WAL MiB', max: maxWAL, color: '#059669', value: (sample: Report['resources'][number]) => sample.wal_bytes / 2 ** 20 }];
  return <div className="grid gap-3 md:grid-cols-2">{lines.map((line) => <div key={line.label} className="rounded border border-fd-border p-3 text-xs"><p>{line.label} · {zh ? '纵轴上限 ' : 'Y maximum: '}{number(line.max)} · {zh ? '横轴秒 ' : 'X seconds: '}0–{number(maxTime)}</p><svg viewBox="0 0 480 180" role="img" aria-label={line.label} className="w-full text-fd-foreground"><path d="M10 10V165H470" fill="none" stroke="currentColor" opacity={0.3} /><polyline points={samples.map((sample) => `${10 + sample.seconds / maxTime * 460},${165 - line.value(sample) / line.max * 150}`).join(' ')} fill="none" stroke={line.color} strokeWidth={2} /></svg></div>)}</div>;
}
