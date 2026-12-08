// Terminal key encoding for the on-screen key bar. Sequences follow xterm's
// conventions; sticky Ctrl/Alt apply to the next key and then clear.

export interface Modifiers {
  ctrl: boolean;
  alt: boolean;
}

const ESC = '\x1b';
const CSI = '\x1b[';
const SS3 = '\x1bO';

function modifierParam(mods: Modifiers): number {
  let n = 1;
  if (mods.alt) n += 2;
  if (mods.ctrl) n += 4;
  return n;
}

function cursorKey(final: string, mods: Modifiers, applicationCursor: boolean): string {
  const n = modifierParam(mods);
  if (n === 1) return applicationCursor ? SS3 + final : CSI + final;
  return `${CSI}1;${n}${final}`;
}

function tildeKey(number: number, mods: Modifiers): string {
  const n = modifierParam(mods);
  return n === 1 ? `${CSI}${number}~` : `${CSI}${number};${n}~`;
}

export function keySequence(name: string, mods: Modifiers, applicationCursor = false): string {
  switch (name) {
    case 'escape':
      return mods.alt ? ESC + ESC : ESC;
    case 'tab':
      return mods.alt ? ESC + '\t' : '\t';
    case 'enter':
      return mods.alt ? ESC + '\r' : '\r';
    case 'backspace':
      if (mods.ctrl) return '\x08';
      return mods.alt ? ESC + '\x7f' : '\x7f';
    case 'space':
      if (mods.ctrl) return '\x00';
      return mods.alt ? ESC + ' ' : ' ';
    case 'up':
      return cursorKey('A', mods, applicationCursor);
    case 'down':
      return cursorKey('B', mods, applicationCursor);
    case 'right':
      return cursorKey('C', mods, applicationCursor);
    case 'left':
      return cursorKey('D', mods, applicationCursor);
    case 'home':
      return cursorKey('H', mods, applicationCursor);
    case 'end':
      return cursorKey('F', mods, applicationCursor);
    case 'insert':
      return tildeKey(2, mods);
    case 'delete':
      return tildeKey(3, mods);
    case 'pageup':
      return tildeKey(5, mods);
    case 'pagedown':
      return tildeKey(6, mods);
    case 'f1':
    case 'f2':
    case 'f3':
    case 'f4': {
      const final = { f1: 'P', f2: 'Q', f3: 'R', f4: 'S' }[name]!;
      const n = modifierParam(mods);
      return n === 1 ? SS3 + final : `${CSI}1;${n}${final}`;
    }
    case 'f5':
      return tildeKey(15, mods);
    case 'f6':
      return tildeKey(17, mods);
    case 'f7':
      return tildeKey(18, mods);
    case 'f8':
      return tildeKey(19, mods);
    case 'f9':
      return tildeKey(20, mods);
    case 'f10':
      return tildeKey(21, mods);
    case 'f11':
      return tildeKey(23, mods);
    case 'f12':
      return tildeKey(24, mods);
    default:
      return '';
  }
}

/** Applies sticky modifiers to one typed character. Multi-character input is left alone. */
export function modifyTextInput(data: string, mods: Modifiers): string {
  if (!mods.ctrl && !mods.alt) return data;
  const chars = Array.from(data);
  if (chars.length !== 1) return data;
  let out = chars[0];
  const code = out.codePointAt(0)!;
  if (mods.ctrl) {
    if (code >= 0x61 && code <= 0x7a) out = String.fromCharCode(code - 0x60);
    else if (code >= 0x41 && code <= 0x5a) out = String.fromCharCode(code - 0x40);
    else if (code === 0x20 || code === 0x40) out = '\x00';
    else if (code >= 0x40 && code <= 0x5f) out = String.fromCharCode(code - 0x40);
    else if (code === 0x3f) out = '\x7f';
  }
  if (mods.alt) out = ESC + out;
  return out;
}

const SHORTCUTS: Record<string, string> = {
  'ctrl-a': '\x01',
  'ctrl-b': '\x02',
  'ctrl-c': '\x03',
  'ctrl-d': '\x04',
  'ctrl-e': '\x05',
  'ctrl-f': '\x06',
  'ctrl-g': '\x07',
  'ctrl-k': '\x0b',
  'ctrl-l': '\x0c',
  'ctrl-n': '\x0e',
  'ctrl-p': '\x10',
  'ctrl-r': '\x12',
  'ctrl-u': '\x15',
  'ctrl-w': '\x17',
  'ctrl-z': '\x1a',
};

export function shortcutSequence(name: string): string {
  return SHORTCUTS[name] ?? '';
}