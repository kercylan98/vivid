import { Inter } from 'next/font/google';
import { Provider } from '@/components/provider';
import type { Locale } from '@/lib/i18n';
import type { Metadata } from 'next';
import type { ReactNode } from 'react';
import '@/app/global.css';

const inter = Inter({ subsets: ['latin'] });
const baseUrl = process.env.METADATA_BASE ||
  (process.env.BASE_PATH ? 'https://kercylan98.github.io' : 'http://localhost:3000');

export const siteMetadata: Metadata = { metadataBase: new URL(baseUrl) };

export function SiteLayout({ children, locale }: { children: ReactNode; locale: Locale }) {
  return (
    <html lang={locale === 'zh' ? 'zh-CN' : 'en'} className={inter.className} suppressHydrationWarning>
      <body className="flex min-h-screen flex-col">
        <Provider locale={locale}>{children}</Provider>
      </body>
    </html>
  );
}
