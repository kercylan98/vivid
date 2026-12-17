import { SiteLayout, siteMetadata } from '@/components/site-layout';

export const metadata = siteMetadata;

export default function Layout({ children }: LayoutProps<'/'>) {
  return <SiteLayout locale="en">{children}</SiteLayout>;
}
