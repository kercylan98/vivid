import { defineI18n } from 'fumadocs-core/i18n';
import { localeConfig } from './locales.mjs';

export const i18n = defineI18n(localeConfig);
export { localePath } from './locales.mjs';
export type Locale = 'zh' | 'en';
