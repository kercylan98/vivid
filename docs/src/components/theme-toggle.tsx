'use client';

import { Moon, Sun } from 'lucide-react';
import { useTheme } from 'next-themes';
import { useI18n } from 'fumadocs-ui/contexts/i18n';
import { flushSync } from 'react-dom';
import { useRef, type MouseEvent } from 'react';

export function ThemeToggle() {
  const { setTheme } = useTheme();
  const { text } = useI18n();
  const active = useRef<ViewTransition | null>(null);

  function toggle(event: MouseEvent<HTMLButtonElement>) {
    const root = document.documentElement;
    const next = root.classList.contains('dark') ? 'light' : 'dark';
    active.current?.skipTransition();
    if (!document.startViewTransition || window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
      setTheme(next);
      return;
    }
    const rect = event.currentTarget.getBoundingClientRect();
    // 键盘激活没有指针坐标，仍从按钮中心展开。
    const x = event.detail === 0 ? rect.left + rect.width / 2 : event.clientX;
    const y = event.detail === 0 ? rect.top + rect.height / 2 : event.clientY;
    const radius = Math.hypot(Math.max(x, innerWidth - x), Math.max(y, innerHeight - y));
    root.style.setProperty('--theme-x', `${x}px`);
    root.style.setProperty('--theme-y', `${y}px`);
    root.style.setProperty('--theme-radius', `${radius}px`);
    root.dataset.themeTransition = 'true';
    // 浏览器合成旧/新视图；不在 JS 中遍历 DOM、编码截图或阻塞滚动。
    const transition = document.startViewTransition(() => flushSync(() => setTheme(next)));
    active.current = transition;
    void transition.finished.catch(() => {}).finally(() => {
      if (active.current !== transition) return;
      active.current = null;
      delete root.dataset.themeTransition;
    });
  }

  return (
    <button type="button" data-theme-toggle aria-label={text.chooseTheme} title={text.chooseTheme}
      onClick={toggle} className="inline-flex size-9 items-center justify-center rounded-full text-fd-muted-foreground hover:bg-fd-accent hover:text-fd-accent-foreground focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-fd-ring">
      <Sun aria-hidden className="hidden size-4 dark:block" />
      <Moon aria-hidden className="size-4 dark:hidden" />
    </button>
  );
}
