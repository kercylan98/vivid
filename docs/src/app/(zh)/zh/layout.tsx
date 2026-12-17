import { SiteLayout, siteMetadata } from '@/components/site-layout';

export const metadata = siteMetadata;

export default function Layout({ children }: LayoutProps<'/zh'>) {
  return <SiteLayout locale="zh">{children}</SiteLayout>;
}
