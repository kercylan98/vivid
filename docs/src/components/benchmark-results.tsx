import rawResults from '../../public/benchmarks/results.json';
import learnerResults from '../../public/benchmarks/learner-query.json';
import controlResults from '../../public/benchmarks/control-routing.json';
import placementResults from '../../public/benchmarks/placement.json';
import storeResults from '../../public/benchmarks/cluster-store.json';
import routerResults from '../../public/benchmarks/router.json';

// JSON 样本依次为 ns/op、B/op、allocs/op；绘图脚本校验列数。
type Sample = number[];
type BenchmarkCase = {
  label: string;
  benchmark: string;
  benchtime: string;
  samples: Sample[];
};
type BenchmarkGroup = {
  title: string;
  unit: string;
  scale: number;
  cases: BenchmarkCase[];
};

const results: { groups: Record<string, BenchmarkGroup> } = {
  groups: { ...rawResults.groups, ...learnerResults.groups, ...controlResults.groups, ...placementResults.groups, ...storeResults.groups, ...routerResults.groups },
};

export function BenchmarkDataLink({ locale = 'en' }: { locale?: 'zh' | 'en' }) {
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  const sources = [
    ['results', locale === 'en' ? 'Core' : '核心基准'],
    ['learner-query', locale === 'en' ? 'Learner queries' : 'Learner 查询'],
    ['control-routing', locale === 'en' ? 'Virtual routing and sessions' : '虚拟路由与会话'],
    ['placement', locale === 'en' ? 'Placement' : '候选节点排序'],
    ['cluster-store', locale === 'en' ? 'Cluster shared storage' : '集群共享存储'],
    ['router', locale === 'en' ? 'Routers and services' : 'Router 与服务发现'],
  ];
  return (
    <span>
      {locale === 'en' ? 'Raw benchmark data (JSON): ' : '基准原始数据（JSON）：'}
      {sources.map(([file, label], index) => (
        <span key={file}>
          {index > 0 && ' · '}
          <a href={`${basePath}/benchmarks/${file}.json`}>{label}</a>
        </span>
      ))}
    </span>
  );
}

function median(samples: Sample[], column: number): number {
  const values = samples.map((sample) => sample[column]).sort((a, b) => a - b);
  return values[Math.floor(values.length / 2)];
}

// 英文图直接使用相同 JSON 样本和基准标识，颜色由 CSS 继承，无需客户端重绘。
function EnglishChart({ data }: { data: BenchmarkGroup }) {
  const limit = Math.max(...data.cases.flatMap((item) => item.samples.map((s) => s[0]))) * 1.08 || 1;
  const x = (value: number) => 370 + value / limit * 530;
  const height = 95 + data.cases.length * 65;
  return <svg role="img" aria-label="Benchmark samples, ranges and medians; full results in the table below" viewBox={`0 0 960 ${height}`} className="w-full min-w-[760px] bg-fd-card text-fd-foreground">
    <text x={370} y={26} fill="currentColor" fontSize={13}>Samples · range · median ◆ ({data.unit})</text>
    {[0, 1, 2, 3, 4].map((tick) => <g key={tick}>
      <line x1={370 + tick * 132.5} x2={370 + tick * 132.5} y1={40} y2={height - 30} stroke="currentColor" opacity={0.12} />
      <text x={370 + tick * 132.5} y={height - 10} textAnchor="middle" fontSize={11} fill="currentColor">{(limit * tick / 4 / data.scale).toLocaleString('en-US', { maximumFractionDigits: 2 })}</text>
    </g>)}
    {data.cases.map((item, index) => {
      const y = 65 + index * 65;
      const values = item.samples.map((s) => s[0]);
      const center = x(median(item.samples, 0));
      const label = item.benchmark.replace(/^Benchmark/, '');
      return <g key={item.benchmark}>
        <title>{item.benchmark}</title>
        <text x={12} y={y + 4} fontSize={11} fill="currentColor">{label.length > 45 ? `${label.slice(0, 42)}…` : label}</text>
        <line x1={x(Math.min(...values))} x2={x(Math.max(...values))} y1={y} y2={y} stroke="currentColor" strokeWidth={2} />
        {values.map((v, i) => <circle key={i} cx={x(v)} cy={y + (i - 1) * 4} r={3} className="fill-blue-600 dark:fill-blue-400" />)}
        <path d={`M ${center} ${y - 6} l 6 6 -6 6 -6 -6 Z`} className="fill-blue-600 dark:fill-blue-400" />
      </g>;
    })}
  </svg>;
}

export function BenchmarkResults({ group, locale = 'en' }: { group: string; locale?: 'zh' | 'en' }) {
  const data = results.groups[group];
  const en = locale === 'en';
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';

  return (
    <figure className="my-6">
      <div className="overflow-x-auto rounded-xl border border-fd-border">
        {en ? <EnglishChart data={data} /> : <>
        {/* 静态图不依赖客户端脚本，亮暗主题使用同一份样本生成。 */}
        {/* eslint-disable @next/next/no-img-element */}
        <img
          className="block w-full min-w-[760px] dark:hidden"
          src={`${basePath}/benchmarks/${group}-light.svg`}
          alt={`${data.title}：三次样本、范围及中位数，具体数值见下表。`}
          width={960}
          height={180 + data.cases.length * 96}
          loading="lazy"
        />
        <img
          className="hidden w-full min-w-[760px] dark:block"
          src={`${basePath}/benchmarks/${group}-dark.svg`}
          alt={`${data.title}：三次样本、范围及中位数，具体数值见下表。`}
          width={960}
          height={180 + data.cases.length * 96}
          loading="lazy"
        />
        {/* eslint-enable @next/next/no-img-element */}
        </>}
      </div>
      <figcaption className="mt-2 text-sm text-fd-muted-foreground">
        {en ? 'Dots are individual samples, lines show the range, and diamonds mark the median. The axis starts at zero; lower is faster. Rows match the table below.' : '圆点为每次样本，横线为样本范围，菱形为中位数；横轴从零开始，耗时越低越好。'}
      </figcaption>
      <div className="overflow-x-auto">
        <table className="min-w-[760px] text-sm [&_td]:whitespace-nowrap [&_th]:whitespace-nowrap">
          <caption className="sr-only">{en ? `${group}: time and allocations` : `${data.title}的耗时与内存分配`}</caption>
          <thead>
            <tr>
              <th>{en ? 'Benchmark' : '场景'}</th>
              <th>{en ? 'Median ns/op' : '中位 ns/op'}</th>
              <th>{en ? 'Range ns/op' : '样本范围 ns/op'}</th>
              <th>{en ? 'Median B/op' : '中位 B/op'}</th>
              <th>{en ? 'Median allocs/op' : '中位 allocs/op'}</th>
            </tr>
          </thead>
          <tbody>
            {data.cases.map((item) => {
              const times = item.samples.map((sample) => sample[0]);
              const format = (value: number) => value.toLocaleString('en-US');
              return (
                <tr key={item.benchmark}>
                  <td title={`${item.benchmark}, ${item.benchtime}`}>{en ? item.benchmark.replace(/^Benchmark/, '') : item.label}</td>
                  <td>{format(median(item.samples, 0))}</td>
                  <td>{format(Math.min(...times))}–{format(Math.max(...times))}</td>
                  <td>{median(item.samples, 1)}</td>
                  <td>{median(item.samples, 2)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </figure>
  );
}
