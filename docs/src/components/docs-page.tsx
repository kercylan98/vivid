import { getPageImage, source } from '@/lib/source';
import { DocsBody, DocsDescription, DocsPage, DocsTitle } from 'fumadocs-ui/layouts/docs/page';
import { notFound } from 'next/navigation';
import { getMDXComponents } from '@/mdx-components';
import type { Metadata } from 'next';
import { createRelativeLink } from 'fumadocs-ui/mdx';
import type { Locale } from '@/lib/i18n';

export function DocumentationPage({ slug, locale }: { slug?: string[]; locale: Locale }) {
  const page = source.getPage(slug, locale);
  if (!page) notFound();
  const MDX = page.data.body;
  return (
    <DocsPage toc={page.data.toc} full={page.data.full}>
      <DocsTitle>{page.data.title}</DocsTitle>
      <DocsDescription>{page.data.description}</DocsDescription>
      <DocsBody><MDX components={getMDXComponents({ a: createRelativeLink(source, page) })} /></DocsBody>
    </DocsPage>
  );
}

export function documentationParams(locale: Locale) {
  return source.getPages(locale).map((page) => ({ slug: page.slugs }));
}

export function documentationMetadata(slug: string[] | undefined, locale: Locale): Metadata {
  const page = source.getPage(slug, locale);
  if (!page) notFound();
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  return {
    title: page.data.title,
    description: page.data.description,
    alternates: { languages: {
      'zh-CN': basePath + source.getPage(slug, 'zh')!.url,
      en: basePath + source.getPage(slug, 'en')!.url,
    } },
    openGraph: { images: getPageImage(page).url },
  };
}
