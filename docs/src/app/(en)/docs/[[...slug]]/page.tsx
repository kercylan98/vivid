import { DocumentationPage, documentationMetadata, documentationParams } from '@/components/docs-page';

export default async function Page(props: PageProps<'/docs/[[...slug]]'>) {
  return <DocumentationPage slug={(await props.params).slug} locale="en" />;
}

export function generateStaticParams() { return documentationParams('en'); }

export async function generateMetadata(props: PageProps<'/docs/[[...slug]]'>) {
  return documentationMetadata((await props.params).slug, 'en');
}
