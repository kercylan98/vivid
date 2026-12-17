import { DocumentationPage, documentationMetadata, documentationParams } from '@/components/docs-page';

export default async function Page(props: PageProps<'/zh/docs/[[...slug]]'>) {
  return <DocumentationPage slug={(await props.params).slug} locale="zh" />;
}

export function generateStaticParams() { return documentationParams('zh'); }

export async function generateMetadata(props: PageProps<'/zh/docs/[[...slug]]'>) {
  return documentationMetadata((await props.params).slug, 'zh');
}
