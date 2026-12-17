'use client';

import { useEffect, useId, useRef, useState } from 'react';
import { useI18n } from 'fumadocs-ui/contexts/i18n';

type MermaidProps = { chart?: string; diagram?: string; title?: string };
type Rendered = { svg: string; bindFunctions?: (element: HTMLElement) => void };
type Diagrams = { light: Rendered; dark: Rendered };

// Mermaid 配置为模块级状态，串行生成两种静态视图，避免多个图表互相覆盖主题配置。
let rendering: Promise<unknown> = Promise.resolve();
function renderDiagrams(id: string, content: string): Promise<Diagrams> {
  const result = rendering.then(async () => {
    const mermaid = (await import('mermaid')).default;
    const render = async (theme: 'default' | 'dark') => {
      mermaid.initialize({ startOnLoad: false, securityLevel: 'loose', fontFamily: 'inherit', themeCSS: 'margin: 0;', theme });
      return mermaid.render(`mermaid-${id}-${theme}`, content);
    };
    return { light: await render('default'), dark: await render('dark') };
  });
  rendering = result.catch(() => {});
  return result;
}

export function Mermaid({ chart, diagram, title }: MermaidProps) {
  const content = (diagram ?? chart ?? '').replaceAll('\\n', '\n').trim();
  const id = useId().replace(/[^a-zA-Z0-9_-]/g, '');
  const { locale } = useI18n();
  const [state, setState] = useState<{ content: string; diagrams?: Diagrams; error?: string }>();
  const light = useRef<HTMLDivElement>(null);
  const dark = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!content) return;
    let cancelled = false;
    void renderDiagrams(id, content).then(
      (diagrams) => { if (!cancelled) setState({ content, diagrams }); },
      (error: unknown) => { if (!cancelled) setState({ content, error: String(error) }); },
    );
    return () => { cancelled = true; };
  }, [id, content]);

  const current = state?.content === content ? state : undefined;
  useEffect(() => {
    if (light.current) current?.diagrams?.light.bindFunctions?.(light.current);
    if (dark.current) current?.diagrams?.dark.bindFunctions?.(dark.current);
  }, [current]);

  return <figure className="mermaid-figure my-6">
    {title ? <figcaption className="mb-2 text-center text-sm text-fd-muted-foreground">{title}</figcaption> : null}
    {current?.error ? <div role="alert" className="rounded-xl border p-4 text-sm">
      <p>{locale === 'en' ? 'Unable to render diagram' : '图表渲染失败'}</p>
      <pre className="overflow-auto text-xs">{current.error}</pre>
    </div> : current?.diagrams ? <>
      {/* 主题切换只切换可见性，不重新解析和布局 Mermaid。 */}
      <div ref={light} className="mermaid-diagram overflow-x-auto rounded-xl border p-5 dark:hidden [&>svg]:mx-auto [&>svg]:max-w-full" dangerouslySetInnerHTML={{ __html: current.diagrams.light.svg }} />
      <div ref={dark} className="mermaid-diagram hidden overflow-x-auto rounded-xl border p-5 dark:block [&>svg]:mx-auto [&>svg]:max-w-full" dangerouslySetInnerHTML={{ __html: current.diagrams.dark.svg }} />
    </> : <div aria-busy="true" className="flex min-h-[120px] items-center justify-center rounded-xl border p-5 text-sm text-fd-muted-foreground">
      {locale === 'en' ? 'Loading diagram…' : '加载图表…'}
    </div>}
  </figure>;
}
