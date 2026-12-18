'use client';

import { useState } from 'react';
import data from '../../public/benchmarks/sharding-mix.json';

type Series = { confirmed: number; unknown: number; failed: number; read_checks: number; latency_nanoseconds: number[] };
type Phase = { name: string; seconds: number; shards: { id: number; series: Record<string, Series> }[] };
type Profile = {
  id: string;
  evidence: { toolchain: string; sourceSHA256: string; finishedUtc: string; maxProcs: number };
  report: {
    shards: number; replicas_per_shard: number; records_per_shard: number; value_bytes: number; state_padding_bytes: number;
    layout: string; operations_per_kind_per_healthy_shard_phase: number; phases: Phase[];
    audited_records: number; audited_actors: number;
    resources: { phase: string; heap_alloc_bytes: number; goroutines: number; wal_bytes: number; disk_other_bytes: number }[];
    recoveries: { name: string; shard: number; seconds: number; replicas: number; scope: string }[];
  };
};

const profiles = data.profiles as Profile[];
const colors = ['#3b82f6', '#d97706', '#059669'];
const operations = ['shared_store_write', 'actor_state_save', 'ownership_check'];
const format = (value: number) => value.toLocaleString('en-US', { maximumFractionDigits: 3 });
function median(values: number[]) {
  if (values.length === 0) return 0;
  const sorted = [...values].sort((a, b) => a - b);
  const mid = sorted.length >> 1;
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
}

// 图表、样本与恢复表均来自同一份实测报告，不估算分位数或容量上限。
export function ShardingCapacityResults({ locale = 'en' }: { locale?: 'en' | 'zh' }) {
  const [profileIndex, setProfileIndex] = useState(0);
  const [phaseIndex, setPhaseIndex] = useState(0);
  const [measure, setMeasure] = useState('latency');
  const zh = locale === 'zh';
  const profile = profiles[profileIndex];
  const report = profile.report;
  const phase = report.phases[phaseIndex] ?? report.phases[0];
  const names = zh ? ['共享存储写入', 'Actor 状态保存', '归属复核'] : ['Shared storage write', 'Actor state save', 'Ownership check'];
  const phaseNames: Record<string, string> = zh ? { baseline: '健康', shard_unavailable: '分片 0 不可用', shard_recovered: '分片恢复', compaction: '并发压缩', wal_restarted: '原 WAL 重启后' } : {};
  const rows = phase.shards.flatMap((shard) => operations.map((kind, i) => ({
    shard: shard.id, kind, name: names[i], series: shard.series[kind], color: colors[i],
  })));
  const values = rows.map(({ series }) => measure === 'latency' ? median(series.latency_nanoseconds) / 1e6 : series.confirmed / phase.seconds);
  const maximum = Math.max(1, ...values);
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  return <figure className="my-6 space-y-5">
    <div className="flex flex-wrap gap-3 text-sm">
      <label>{zh ? '部署档 ' : 'Profile '}<select className="rounded border border-fd-border bg-fd-background p-2" value={profileIndex} onChange={(event) => { setProfileIndex(Number(event.target.value)); setPhaseIndex(0); }}>
        {profiles.map((item, i) => <option key={item.id} value={i}>{item.report.shards} {zh ? '片' : 'shards'} × {item.report.replicas_per_shard} {zh ? '副本' : 'replicas'} · {item.report.state_padding_bytes / 1024} KiB {zh ? '状态填充' : 'state padding'}</option>)}
      </select></label>
      <label>{zh ? '阶段 ' : 'Phase '}<select className="rounded border border-fd-border bg-fd-background p-2" value={phaseIndex} onChange={(event) => setPhaseIndex(Number(event.target.value))}>
        {report.phases.map((item, i) => <option key={item.name} value={i}>{phaseNames[item.name] ?? item.name}</option>)}
      </select></label>
      <label>{zh ? '指标 ' : 'Measure '}<select className="rounded border border-fd-border bg-fd-background p-2" value={measure} onChange={(event) => setMeasure(event.target.value)}>
        <option value="latency">{zh ? '请求中位耗时 ms' : 'Median request time, ms'}</option>
        <option value="throughput">{zh ? '阶段确认数/秒' : 'Confirmed / phase second'}</option>
      </select></label>
    </div>
    <figcaption className="text-sm text-fd-muted-foreground">
      {data.environment.cpu}; {data.environment.platform}; {zh ? '本地 D: WAL，磁盘型号未记录' : 'Local D: WAL; disk model not recorded'}.<br />
      {zh ? '每片预填' : 'Per-shard prefill:'} {report.records_per_shard} × {report.value_bytes} B; {zh ? '每个健康片每类每阶段' : 'each kind / healthy shard / phase:'} {report.operations_per_kind_per_healthy_shard_phase}; {zh ? '阶段墙钟' : 'phase wall time:'} {format(phase.seconds)} s.
      {' '}{zh ? '延迟包含失败与未知请求；故障片每类仅发送一次。吞吐分母为整个阶段墙钟，不是持续压测峰值。' : 'Latency includes failed and unknown requests. The failed shard receives one attempt per kind. Rates use the full phase wall time, not peak sustained throughput.'}
    </figcaption>
    <div className="overflow-x-auto rounded border border-fd-border">
      <svg role="img" aria-label={zh ? '逐片请求耗时或确认速率，完整数值见下表' : 'Per-shard request times or confirmation rates; full values follow'} viewBox={`0 0 900 ${60 + rows.length * 34}`} className="w-full min-w-[650px] bg-fd-card text-fd-foreground">
        {[0, 1, 2, 3, 4].map((tick) => <g key={tick}>
          <line x1={245 + tick * 135} x2={245 + tick * 135} y1={26} y2={35 + rows.length * 34} stroke="currentColor" opacity={0.12} />
          <text x={245 + tick * 135} y={18} fontSize={11} fill="currentColor">{format(maximum * tick / 4)}</text>
        </g>)}
        {rows.map((row, i) => <g key={`${row.shard}/${row.kind}`}>
          <text x={10} y={52 + i * 34} fontSize={12} fill="currentColor">{row.shard} · {row.name}</text>
          <rect x={245} y={37 + i * 34} width={values[i] / maximum * 540} height={20} rx={3} fill={row.color} />
          <text x={252 + values[i] / maximum * 540} y={52 + i * 34} fontSize={11} fill="currentColor">{format(values[i])}</text>
        </g>)}
      </svg>
    </div>
    <div className="overflow-x-auto"><table className="min-w-[780px] text-sm">
      <thead><tr>{(zh ? ['片/操作', '样本', '确认', '未知', '失败', '只读核对', '最小 ms', '中位 ms', '最大 ms'] : ['Shard / operation', 'Samples', 'Confirmed', 'Unknown', 'Failed', 'Read checks', 'Min ms', 'Median ms', 'Max ms']).map((name) => <th key={name}>{name}</th>)}</tr></thead>
      <tbody>{rows.map(({ shard, kind, name, series: s }) => <tr key={`${shard}/${kind}`}>
        <td>{shard} · {name}</td><td>{s.latency_nanoseconds.length}</td><td>{s.confirmed}</td><td>{s.unknown}</td><td>{s.failed}</td><td>{s.read_checks}</td>
        <td>{s.latency_nanoseconds.length ? format(Math.min(...s.latency_nanoseconds) / 1e6) : '—'}</td><td>{s.latency_nanoseconds.length ? format(median(s.latency_nanoseconds) / 1e6) : '—'}</td><td>{s.latency_nanoseconds.length ? format(Math.max(...s.latency_nanoseconds) / 1e6) : '—'}</td>
      </tr>)}</tbody>
    </table></div>
    <details><summary>{zh ? '当前阶段全部请求样本（ms）' : 'All request samples in this phase (ms)'}</summary>
      {rows.map((row) => <p key={`${row.shard}/${row.kind}`} className="break-words font-mono text-xs">{row.shard}/{row.kind}: {row.series.latency_nanoseconds.map((n) => format(n / 1e6)).join(', ')}</p>)}
    </details>
    <div className="overflow-x-auto"><table className="text-sm"><caption>{zh ? '恢复确认：停止完成后起表，包含启动与多数派读取；quorum_restore 另含未知结果只读核对' : 'Recovery: timed after shutdown, including startup and majority read; quorum_restore also reconciles unknown outcomes'}</caption>
      <thead><tr>{(zh ? ['恢复动作', '分片', '副本数', '秒'] : ['Recovery action', 'Shard', 'Replicas', 'Seconds']).map((name) => <th key={name}>{name}</th>)}</tr></thead>
      <tbody>{report.recoveries.map((item, i) => <tr key={i}><td>{item.name}</td><td>{item.shard}</td><td>{item.replicas}</td><td>{format(item.seconds)}</td></tr>)}</tbody>
    </table></div>
    <div className="overflow-x-auto"><table className="min-w-[650px] text-sm"><caption>{zh ? '资源自然采样（所有本地节点合计）' : 'Natural resource samples (all local nodes combined)'}</caption>
      <thead><tr>{(zh ? ['阶段', '堆 MiB', 'goroutine', 'WAL MiB', '其他磁盘 MiB'] : ['Phase', 'Heap MiB', 'Goroutines', 'WAL MiB', 'Other disk MiB']).map((name) => <th key={name}>{name}</th>)}</tr></thead>
      <tbody>{report.resources.map((item) => <tr key={item.phase}><td>{phaseNames[item.phase] ?? item.phase}</td><td>{format(item.heap_alloc_bytes / 2 ** 20)}</td><td>{item.goroutines}</td><td>{format(item.wal_bytes / 2 ** 20)}</td><td>{format(item.disk_other_bytes / 2 ** 20)}</td></tr>)}</tbody>
    </table></div>
    <p className="text-sm text-fd-muted-foreground">{profile.evidence.toolchain}; GOMAXPROCS={profile.evidence.maxProcs}; {profile.evidence.finishedUtc}; {zh ? '逐项审计' : 'Audited'} {report.audited_records} {zh ? '条记录、' : 'records, '} {report.audited_actors} Actors.<br />SHA256: <code className="break-all">{profile.evidence.sourceSHA256}</code><br />
      <a href={`${basePath}/benchmarks/sharding-mix.json`}>{zh ? '全部部署档、原始样本与验收证据（JSON）' : 'All profiles, raw samples and acceptance evidence (JSON)'}</a>
    </p>
  </figure>;
}
