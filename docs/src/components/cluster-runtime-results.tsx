import results from '../../public/benchmarks/cluster-runtime.json';

type Row = { name: string; samples: number[]; unit: string };

// 图与表直接使用同一组原始样本，兼容主题并避免客户端图表依赖。
export function ClusterRuntimeResults({ group, locale = 'en' }: { group: string; locale?: 'en' | 'zh' }) {
  const zh = locale === 'zh';
  const groups = results.groups as Record<string, Row[]>;
  const rows = groups[group];
  if (!rows?.length) return null;
  const memory = groups[`${group}-allocations`];
  const allocations = groups[`${group}-allocation-count`];
  const samples = (values?: number[]) => values?.map((value) => value.toLocaleString('en-US', { maximumFractionDigits: 3 })).join(' / ');
  const limit = Math.max(1, ...rows.flatMap((row) => row.samples));
  return <figure className="my-6 space-y-3">
    <div className="overflow-x-auto rounded-xl border border-fd-border">
      <svg role="img" aria-label={zh ? '全部测量样本；完整数值见下表' : 'Every measured sample; full values follow'} viewBox={`0 0 900 ${rows.length * 60 + 30}`} className="w-full min-w-[680px] text-fd-foreground">
        {rows.map((row, i) => <g key={row.name}>
          <text x={12} y={i * 60 + 30} fill="currentColor" fontSize={12}>{row.name}</text>
          <line x1={330} x2={830} y1={i * 60 + 25} y2={i * 60 + 25} stroke="currentColor" opacity={0.15} />
          {row.samples.map((value, sample) => <circle key={sample} cx={330 + value / limit * 500} cy={i * 60 + 25 + (sample - (row.samples.length - 1) / 2) * 7} r={4} className="fill-blue-600 dark:fill-blue-400"><title>{value} {row.unit}</title></circle>)}
        </g>)}
      </svg>
    </div>
    <div className="overflow-x-auto"><table className="min-w-[640px] text-sm"><thead><tr><th>{zh ? '测量项' : 'Measurement'}</th><th>{zh ? '全部样本' : 'Every sample'}</th><th>{zh ? '单位' : 'Unit'}</th>{memory && <th>B/op</th>}{allocations && <th>allocs/op</th>}</tr></thead><tbody>
      {rows.map((row) => <tr key={row.name}><td>{row.name}</td><td>{samples(row.samples)}</td><td>{row.unit}</td>{memory && <td>{samples(memory.find((item) => item.name === row.name)?.samples)}</td>}{allocations && <td>{samples(allocations.find((item) => item.name === row.name)?.samples)}</td>}</tr>)}
    </tbody></table></div>
    <figcaption className="text-sm text-fd-muted-foreground">{zh ? '每个圆点对应一个样本，横轴从零开始；不同分组不可直接比较。' : 'Each dot represents one sample; the axis starts at zero. Groups have different scopes.'} <a href={`${process.env.NEXT_PUBLIC_BASE_PATH ?? ''}/benchmarks/cluster-runtime.json`}>{zh ? '环境、源码指纹与原始数据' : 'Environment, source fingerprints and raw evidence'}</a></figcaption>
  </figure>;
}
