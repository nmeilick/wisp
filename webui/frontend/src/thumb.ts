// A terminal drawn small into one canvas. A headless terminal keeps the screen;
// painting puts every row on whole device pixels and draws box and block
// characters as shapes, so a scaled picture has no seams between rows or cells.

import { Terminal, type IBufferCell } from '@xterm/headless';
import type { ITheme } from '@xterm/xterm';
import { TERMINAL_THEME } from './theme';

const CELL_RATIO = 0.5;
const PAINT_MS = 180;
const ANSI: (keyof ITheme)[] = [
  'black',
  'red',
  'green',
  'yellow',
  'blue',
  'magenta',
  'cyan',
  'white',
  'brightBlack',
  'brightRed',
  'brightGreen',
  'brightYellow',
  'brightBlue',
  'brightMagenta',
  'brightCyan',
  'brightWhite',
];

function palette(i: number, theme: ITheme): string {
  if (i < 16) return (theme[ANSI[i]] as string | undefined) ?? theme.foreground ?? '#888';
  if (i < 232) {
    const n = i - 16;
    const v = (x: number) => (x === 0 ? 0 : 55 + x * 40);
    return `rgb(${v(Math.floor(n / 36))},${v(Math.floor(n / 6) % 6)},${v(n % 6)})`;
  }
  const g = 8 + (i - 232) * 10;
  return `rgb(${g},${g},${g})`;
}

function rgb(c: number): string {
  return `#${c.toString(16).padStart(6, '0')}`;
}

const BOX: Record<string, [number, number, number, number]> = {
  '─': [0, 1, 0, 1], '━': [0, 2, 0, 2], '│': [1, 0, 1, 0], '┃': [2, 0, 2, 0],
  '┌': [0, 1, 1, 0], '┐': [0, 0, 1, 1], '└': [1, 1, 0, 0], '┘': [1, 0, 0, 1],
  '╭': [0, 1, 1, 0], '╮': [0, 0, 1, 1], '╰': [1, 1, 0, 0], '╯': [1, 0, 0, 1],
  '┏': [0, 2, 2, 0], '┓': [0, 0, 2, 2], '┗': [2, 2, 0, 0], '┛': [2, 0, 0, 2],
  '├': [1, 1, 1, 0], '┤': [1, 0, 1, 1], '┬': [0, 1, 1, 1], '┴': [1, 1, 0, 1], '┼': [1, 1, 1, 1],
  '═': [0, 2, 0, 2], '║': [2, 0, 2, 0], '╔': [0, 2, 2, 0], '╗': [0, 0, 2, 2], '╚': [2, 2, 0, 0], '╝': [2, 0, 0, 2],
  '╴': [0, 0, 0, 1], '╶': [0, 1, 0, 0], '╵': [1, 0, 0, 0], '╷': [0, 0, 1, 0],
};

const BLOCK: Record<string, [number, number, number, number, number]> = {
  '█': [0, 0, 8, 8, 1], '▀': [0, 0, 8, 4, 1], '▄': [0, 4, 8, 4, 1], '▌': [0, 0, 4, 8, 1], '▐': [4, 0, 4, 8, 1],
  ' ': [0, 7, 8, 1, 1], '▂': [0, 6, 8, 2, 1], '▃': [0, 5, 8, 3, 1], '▅': [0, 3, 8, 5, 1], '▆': [0, 2, 8, 6, 1],
  '▇': [0, 1, 8, 7, 1], '▔': [0, 0, 8, 1, 1], '▏': [0, 0, 1, 8, 1], '▕': [7, 0, 1, 8, 1],
  '░': [0, 0, 8, 8, 0.25], '▒': [0, 0, 8, 8, 0.5], '▓': [0, 0, 8, 8, 0.75],
};

export class ThumbScreen {
  private readonly term: Terminal;
  private canvas: HTMLCanvasElement | null = null;
  private theme: ITheme = TERMINAL_THEME;
  private readonly well = '#080d16';
  private timer: ReturnType<typeof setTimeout> | undefined;
  private lastPaint = 0;
  private gone = false;
  private readonly cell: IBufferCell;

  constructor(cols: number, rows: number) {
    this.term = new Terminal({
      cols: Math.max(2, cols),
      rows: Math.max(2, rows),
      scrollback: 0,
      allowProposedApi: true,
    });
    this.cell = this.term.buffer.active.getNullCell();
  }

  attach(canvas: HTMLCanvasElement | null) {
    this.canvas = canvas;
    this.paint();
  }

  setTheme(theme: ITheme) {
    this.theme = theme;
    this.paint();
  }

  /** Writes terminal bytes; xterm decodes UTF-8 across chunks. */
  write(data: Uint8Array) {
    this.term.write(data, () => this.schedule());
  }

  /** Clears the terminal and sizes it, as a reset frame asks. */
  reset(cols: number, rows: number) {
    this.term.reset();
    this.size(cols, rows);
    this.schedule();
  }

  resize(cols: number, rows: number) {
    this.size(cols, rows);
    this.schedule();
  }

  /** Shows a short message in place of the screen. */
  message(text: string) {
    this.term.reset();
    this.term.write('\x1b[2m' + text.replace(/[\x00-\x1f\x7f]/g, '') + '\x1b[0m', () => this.schedule());
  }

  destroy() {
    this.gone = true;
    clearTimeout(this.timer);
    this.term.dispose();
  }

  private size(cols?: number, rows?: number) {
    if (cols && rows && cols >= 2 && rows >= 2 && (cols !== this.term.cols || rows !== this.term.rows)) {
      this.term.resize(cols, rows);
    }
  }

  private schedule() {
    if (this.gone || this.timer !== undefined) return;
    const wait = Math.max(0, this.lastPaint + PAINT_MS - performance.now());
    this.timer = setTimeout(() => {
      this.timer = undefined;
      this.paint();
    }, wait);
  }

  paint() {
    const cv = this.canvas;
    if (!cv || this.gone) return;
    this.lastPaint = performance.now();
    const dpr = window.devicePixelRatio || 1;
    const cssW = cv.clientWidth;
    const cssH = cv.clientHeight;
    if (!cssW || !cssH) return;
    const W = Math.round(cssW * dpr);
    const H = Math.round(cssH * dpr);
    if (cv.width !== W || cv.height !== H) {
      cv.width = W;
      cv.height = H;
    }
    const ctx = cv.getContext('2d');
    if (!ctx) return;
    const { cols, rows } = this.term;
    const pad = Math.round(Math.min(W, H) * 0.045);
    const inner = Math.round(4 * dpr);
    const cell = Math.max(
      2,
      Math.min((H - 2 * pad - 2 * inner) / rows, (W - 2 * pad - 2 * inner) / (cols * CELL_RATIO)),
    );
    const cw = cell * CELL_RATIO;
    const tw = Math.round(cols * cw);
    const th = Math.round(rows * cell);
    const sx = Math.round((W - tw) / 2);
    const sy = Math.round((H - th) / 2);
    const bg = this.theme.background ?? '#000';
    const fg = this.theme.foreground ?? '#fff';

    ctx.fillStyle = this.well;
    ctx.fillRect(0, 0, W, H);
    ctx.fillStyle = bg;
    ctx.beginPath();
    ctx.roundRect(sx - inner, sy - inner, tw + 2 * inner, th + 2 * inner, Math.round(5 * dpr));
    ctx.fill();
    ctx.strokeStyle = 'rgba(148, 184, 255, 0.13)';
    ctx.lineWidth = Math.max(1, Math.round(dpr));
    ctx.stroke();

    const font = Math.max(1, Math.round(cw / 0.6));
    const regular = `${font}px 'JetBrains Mono', ui-monospace, monospace`;
    const bold = `600 ${regular}`;
    ctx.textBaseline = 'middle';
    const xs = Array.from({ length: cols + 1 }, (_, c) => sx + Math.round(c * cw));
    const ys = Array.from({ length: rows + 1 }, (_, r) => sy + Math.round(r * cell));
    const buf = this.term.buffer.active;
    const bc = this.cell;
    const text = cell >= 6;
    for (let r = 0; r < rows; r++) {
      const line = buf.getLine(buf.viewportY + r);
      if (!line) continue;
      const y0 = ys[r];
      const ch = ys[r + 1] - y0;
      for (let c = 0; c < cols; c++) {
        line.getCell(c, bc);
        const width = bc.getWidth();
        if (width === 0) continue;
        const x0 = xs[c];
        const x1 = xs[Math.min(cols, c + width)];
        let f = bc.isFgDefault()
          ? fg
          : bc.isFgRGB()
            ? rgb(bc.getFgColor())
            : palette(bc.getFgColor() + (bc.isBold() && bc.getFgColor() < 8 ? 8 : 0), this.theme);
        let b = bc.isBgDefault() ? null : bc.isBgRGB() ? rgb(bc.getBgColor()) : palette(bc.getBgColor(), this.theme);
        if (bc.isInverse()) {
          const was = b ?? bg;
          b = f;
          f = was;
        }
        if (b) {
          ctx.fillStyle = b;
          ctx.fillRect(x0, y0, x1 - x0, ch);
        }
        const chars = bc.getChars();
        if (!chars || chars === ' ' || bc.isInvisible()) continue;
        ctx.globalAlpha = bc.isDim() ? 0.55 : 1;
        ctx.fillStyle = f;
        const block = BLOCK[chars];
        const box = BOX[chars];
        if (block) {
          ctx.globalAlpha *= block[4];
          const bx = x0 + Math.round(((x1 - x0) * block[0]) / 8);
          const by = y0 + Math.round((ch * block[1]) / 8);
          ctx.fillRect(
            bx,
            by,
            Math.max(1, x0 + Math.round(((x1 - x0) * (block[0] + block[2])) / 8) - bx),
            Math.max(1, y0 + Math.round((ch * (block[1] + block[3])) / 8) - by),
          );
        } else if (box) {
          this.box(ctx, box, x0, y0, x1 - x0, ch, dpr);
        } else if (text) {
          ctx.font = bc.isBold() ? bold : regular;
          ctx.fillText(chars, x0, y0 + ch / 2, (x1 - x0) * 1.05);
        } else {
          ctx.globalAlpha *= 0.55;
          ctx.fillRect(x0, y0 + Math.round(ch * 0.3), x1 - x0, Math.max(1, Math.round(ch * 0.4)));
        }
        ctx.globalAlpha = 1;
      }
    }
  }

  private box(
    ctx: CanvasRenderingContext2D,
    arms: [number, number, number, number],
    x: number,
    y: number,
    w: number,
    h: number,
    dpr: number,
  ) {
    const thin = Math.max(1, Math.round(dpr * Math.min(1, h / 12)));
    const mx = x + Math.floor(w / 2);
    const my = y + Math.floor(h / 2);
    const [up, right, down, left] = arms;
    const t = (n: number) => (n === 2 ? thin * 2 : thin);
    if (up) ctx.fillRect(mx - Math.floor(t(up) / 2), y, t(up), my - y + thin);
    if (down) ctx.fillRect(mx - Math.floor(t(down) / 2), my, t(down), y + h - my);
    if (left) ctx.fillRect(x, my - Math.floor(t(left) / 2), mx - x + thin, t(left));
    if (right) ctx.fillRect(mx, my - Math.floor(t(right) / 2), x + w - mx, t(right));
  }
}