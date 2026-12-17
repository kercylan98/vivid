import type { BaseLayoutProps } from 'fumadocs-ui/layouts/shared';
import { ThemeToggle } from '@/components/theme-toggle';
import { i18n, localePath, type Locale } from './i18n';

export function baseOptions(locale: Locale = 'en'): BaseLayoutProps {
  return {
    i18n,
    themeSwitch: { component: <ThemeToggle /> },
    nav: {
      title: 'Vivid',
      url: localePath('/', locale),
    },
    links: [
      { text: locale === 'zh' ? '文档' : 'Documentation', url: localePath('/docs', locale) },
    ],
    githubUrl: 'https://github.com/kercylan98/vivid',
  };
}
