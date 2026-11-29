export type ThemeMode = 'light' | 'dark' | 'system';

const THEME_STORAGE_KEY = 'relay_theme';

class ThemeStore {
  mode = $state<ThemeMode>('system');
  resolved = $state<'light' | 'dark'>('light');
  private mediaQuery: MediaQueryList | null = null;
  private initialized = false;

  init(): void {
    if (this.initialized || typeof window === 'undefined') return;
    this.initialized = true;

    const saved = localStorage.getItem(THEME_STORAGE_KEY);
    if (saved === 'light' || saved === 'dark' || saved === 'system') {
      this.mode = saved;
    } else {
      this.mode = 'system';
    }

    this.mediaQuery = window.matchMedia('(prefers-color-scheme: dark)');
    this.mediaQuery.addEventListener('change', () => {
      if (this.mode === 'system') {
        this.apply();
      }
    });

    this.apply();
  }

  set(next: ThemeMode): void {
    this.mode = next;
    if (typeof localStorage !== 'undefined') {
      localStorage.setItem(THEME_STORAGE_KEY, next);
    }
    this.apply();
  }

  private apply(): void {
    if (typeof document === 'undefined') return;
    const prefersDark = this.mediaQuery
      ? this.mediaQuery.matches
      : typeof window !== 'undefined' && window.matchMedia('(prefers-color-scheme: dark)').matches;
    const isDark = this.mode === 'dark' || (this.mode === 'system' && prefersDark);
    this.resolved = isDark ? 'dark' : 'light';
    document.documentElement.classList.toggle('dark', isDark);
  }
}

export const theme = new ThemeStore();
