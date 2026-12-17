'use client';
import SearchDialog from '@/components/search';
import { RootProvider } from 'fumadocs-ui/provider/next';
import { type ReactNode } from 'react';
import { usePathname, useRouter } from 'next/navigation';
import { localePath, type Locale } from '@/lib/i18n';

export function Provider({ children, locale }: { children: ReactNode; locale: Locale }) {
  const pathname = usePathname();
  const router = useRouter();
  return (
    <RootProvider
      search={{ SearchDialog }}
      theme={{ disableTransitionOnChange: true }}
      i18n={{
        locale,
        locales: [{ locale: 'en', name: 'English' }, { locale: 'zh', name: '简体中文' }],
        onLocaleChange: (next) => {
          if (next === 'zh' || next === 'en') router.push(localePath(pathname, next));
        },
        translations: locale === 'zh' ? {
          search: '搜索文档', searchNoResult: '没有找到结果', toc: '本页目录',
          tocNoHeadings: '暂无章节', lastUpdate: '最后更新', chooseLanguage: '选择语言',
          nextPage: '下一页', previousPage: '上一页', chooseTheme: '切换主题', editOnGithub: '在 GitHub 编辑',
        } : undefined,
      }}
    >
      {children}
    </RootProvider>
  );
}
