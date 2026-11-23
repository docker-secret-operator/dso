export type Theme = 'dark' | 'light'
export const THEME_KEY = 'dso-theme'

/** Inline, pre-paint script (see app/layout.tsx): saved choice, else the OS preference, else dark. */
export const THEME_INIT_SCRIPT =
  "try{var t=localStorage.getItem('dso-theme');if(t!=='light'&&t!=='dark'){t=window.matchMedia&&window.matchMedia('(prefers-color-scheme: light)').matches?'light':'dark'}document.documentElement.dataset.theme=t}catch(e){document.documentElement.dataset.theme='dark'}"

export function currentTheme(): Theme {
  if (typeof document === 'undefined') return 'dark'
  return document.documentElement.dataset.theme === 'light' ? 'light' : 'dark'
}

/** Applies the theme to the page and remembers it (storage failures are not fatal). */
export function applyTheme(theme: Theme) {
  document.documentElement.dataset.theme = theme
  try {
    localStorage.setItem(THEME_KEY, theme)
  } catch {
    /* not persisted; still applied for this visit */
  }
}
