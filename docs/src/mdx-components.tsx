import { Mermaid } from '@/components/mermaid';
import { BenchmarkResults, BenchmarkDataLink } from '@/components/benchmark-results';
import { ShardingCapacityResults } from '@/components/sharding-capacity-results';
import { ShardingExpansionResults } from '@/components/sharding-expansion-results';
import { RemotingTransportResults } from '@/components/remoting-transport-results';
import { ClusterRuntimeResults } from '@/components/cluster-runtime-results';
import { Step, Steps } from 'fumadocs-ui/components/steps';
import defaultMdxComponents from 'fumadocs-ui/mdx';
import type { MDXComponents } from 'mdx/types';

export function getMDXComponents(components?: MDXComponents): MDXComponents {
  return {
    ...defaultMdxComponents,
    Mermaid,
    BenchmarkResults,
    BenchmarkDataLink,
    ShardingCapacityResults,
    ShardingExpansionResults,
    RemotingTransportResults,
    ClusterRuntimeResults,
    Step,
    Steps,
    ...components,
  };
}
