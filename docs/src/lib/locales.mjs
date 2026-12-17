export const localeConfig = {
  defaultLanguage: 'en',
  languages: ['en', 'zh'],
  hideLocale: /** @type {const} */ ('default-locale'),
  // 缺少译文应由校验报告，不将另一种语言冒充当前语言。
  fallbackLanguage: null,
};

/** @param {string} path @param {'en' | 'zh'} locale */
export function localePath(path, locale) {
  const unprefixed = path.replace(/^\/zh(?=\/|$)/, '') || '/';
  return locale === 'zh' ? `/zh${unprefixed === '/' ? '' : unprefixed}` : unprefixed;
}
