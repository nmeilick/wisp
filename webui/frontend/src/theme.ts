import type { ITheme } from '@xterm/xterm';

// One dark palette shared by the full terminal and the small live previews.
export const TERMINAL_THEME: ITheme = {
  background: '#080d16',
  foreground: '#dbe6f5',
  cursor: '#5eead4',
  cursorAccent: '#080d16',
  selectionBackground: 'rgba(94, 234, 212, 0.28)',
  selectionForeground: '#f2f7fd',
  black: '#1b2638',
  red: '#fb7185',
  green: '#34d399',
  yellow: '#fbbf24',
  blue: '#60a5fa',
  magenta: '#c084fc',
  cyan: '#22d3ee',
  white: '#dbe6f5',
  brightBlack: '#64748b',
  brightRed: '#fda4af',
  brightGreen: '#6ee7b7',
  brightYellow: '#fde68a',
  brightBlue: '#93c5fd',
  brightMagenta: '#d8b4fe',
  brightCyan: '#67e8f9',
  brightWhite: '#f8fbff',
};

export const TERMINAL_FONT =
  "'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Consolas, 'Liberation Mono', monospace";