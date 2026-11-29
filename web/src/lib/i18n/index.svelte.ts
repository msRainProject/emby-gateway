import { en, type MessageKey } from './en';
import { zhCN } from './zh-CN';

export type Locale = 'zh-CN' | 'en';
export type { MessageKey };

const LOCALE_STORAGE_KEY = 'relay_locale';

const dictionaries: Record<Locale, Record<MessageKey, string>> = {
  'zh-CN': zhCN,
  en
};

function detectInitialLocale(): Locale {
  if (typeof window === 'undefined') return 'en';
  try {
    const saved = localStorage.getItem(LOCALE_STORAGE_KEY);
    if (saved === 'zh-CN' || saved === 'en') {
      return saved;
    }
  } catch {
    // Ignore restricted storage access
  }
  const navLang = typeof navigator !== 'undefined' ? navigator.language?.toLowerCase() : '';
  return navLang?.startsWith('zh') ? 'zh-CN' : 'en';
}

class I18nStore {
  private _locale = $state<Locale>(detectInitialLocale());
  private initialized = false;

  get locale(): Locale {
    return this._locale;
  }

  init(): void {
    if (this.initialized || typeof window === 'undefined') return;
    this.initialized = true;
    this._locale = detectInitialLocale();
    this.applyDocumentLang();
  }

  setLocale(next: Locale): void {
    this._locale = next;
    if (typeof localStorage !== 'undefined') {
      try {
        localStorage.setItem(LOCALE_STORAGE_KEY, next);
      } catch {
        // Ignore restricted storage access
      }
    }
    this.applyDocumentLang();
  }

  toggle(): void {
    this.setLocale(this._locale === 'zh-CN' ? 'en' : 'zh-CN');
  }

  t(key: MessageKey, params?: Record<string, string | number>): string {
    const dict = dictionaries[this._locale] ?? dictionaries.en;
    let text = dict[key] ?? dictionaries.en[key] ?? key;
    if (params) {
      for (const [k, v] of Object.entries(params)) {
        text = text.replaceAll(`{${k}}`, String(v));
      }
    }
    return text;
  }

  private applyDocumentLang(): void {
    if (typeof document !== 'undefined') {
      document.documentElement.lang = this._locale;
    }
  }
}

export const i18n = new I18nStore();
