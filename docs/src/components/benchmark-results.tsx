import rawResults from '../../public/benchmarks/results.json';
import learnerResults from '../../public/benchmarks/learner-query.json';
import controlResults from '../../public/benchmarks/control-routing.json';
import placementResults from '../../public/benchmarks/placement.json';
import storeResults from '../../public/benchmarks/cluster-store.json';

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
  groups: { ...rawResults.groups, ...learnerResults.groups, ...controlResults.groups, ...placementResults.groups, ...storeResults.groups },
};

export function BenchmarkDataLink() {
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  const sources = [
    ['results', '核心基准'],
    ['learner-query', 'Learner 查询'],
    ['control-routing', '虚拟路由与会话'],
    ['placement', '候选节点排序'],
    ['cluster-store', '集群共享存储'],
  ];
  return (
    <span>
      基准原始数据（JSON）：{' '}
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

export function BenchmarkResults({ group }: { group: string }) {
  const data = results.groups[group];
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';

  return (
    <figure className="my-6">
      <div className="overflow-x-auto rounded-xl border border-fd-border">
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
      </div>
      <figcaption className="mt-2 text-sm text-fd-muted-foreground">
        圆点为每次样本，横线为样本范围，菱形为中位数；横轴从零开始，耗时越低越好。
      </figcaption>
      <div className="overflow-x-auto">
        <table className="min-w-[760px] text-sm [&_td]:whitespace-nowrap [&_th]:whitespace-nowrap">
          <caption className="sr-only">{data.title}的耗时与内存分配</caption>
          <thead>
            <tr>
              <th>场景</th>
              <th>中位 ns/op</th>
              <th>样本范围 ns/op</th>
              <th>中位 B/op</th>
              <th>中位 allocs/op</th>
            </tr>
          </thead>
          <tbody>
            {data.cases.map((item) => {
              const times = item.samples.map((sample) => sample[0]);
              const format = (value: number) => value.toLocaleString('en-US');
              return (
                <tr key={item.benchmark}>
                  <td title={`${item.benchmark}，${item.benchtime}`}>{item.label}</td>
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
