'use client';
import {
  SearchDialog,
  SearchDialogClose,
  SearchDialogContent,
  SearchDialogFooter,
  SearchDialogHeader,
  SearchDialogIcon,
  SearchDialogInput,
  SearchDialogList,
  SearchDialogOverlay,
  type SharedProps,
} from 'fumadocs-ui/components/dialog/search';
import { useDocsSearch } from 'fumadocs-core/search/client';
import { create } from '@orama/orama';
import { useI18n } from 'fumadocs-ui/contexts/i18n';

// https://fumadocs.nodejs.cn/docs/headless/search/orama#tag-filter
async function initOrama(locale?: string) {
  return create({
    schema: { _: 'string' },
    language: locale === 'zh' ? undefined : 'english',
    components: locale === 'zh' ? {
      tokenizer: (await import('@orama/tokenizers/mandarin')).createTokenizer(),
    } : undefined,
  });
}

export default function DefaultSearchDialog(props: SharedProps) {
  const { locale } = useI18n();
  const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';
  // 开发用 API 路由，生产用构建时生成的静态文件
  const from =
    process.env.NODE_ENV === 'development'
      ? `${basePath}/api/search`
      : `${basePath}/search-index.json`;
  const { search, setSearch, query } = useDocsSearch({
    type: 'static',
    from,
    initOrama,
    locale,
  });


  return (
    <SearchDialog search={search} onSearchChange={setSearch} isLoading={query.isLoading} {...props}>
      <SearchDialogOverlay />
      <SearchDialogContent>
        <SearchDialogHeader>
          <SearchDialogIcon />
          <SearchDialogInput />
          <SearchDialogClose />
        </SearchDialogHeader>
        <SearchDialogList items={query.data !== 'empty' ? query.data : null} />
        {query.error ? <p role="alert" className="px-4 py-2 text-sm text-fd-muted-foreground">
          {locale === 'zh' ? '搜索暂时不可用，请通过目录浏览。' : 'Search is unavailable. Browse the sidebar instead.'}
        </p> : null}
        <SearchDialogFooter />
      </SearchDialogContent>
    </SearchDialog>
  );
}
