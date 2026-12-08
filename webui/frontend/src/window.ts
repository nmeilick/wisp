import './csp';
import '@xterm/xterm/css/xterm.css';
import './style.css';
import { FitAddon } from '@xterm/addon-fit';
import { Terminal } from '@xterm/xterm';
import {
  request,
  sessionCommand,
  sessionDir,
  sessionDisplayName,
  sessionLabel,
  sessionPath,
  shortPath,
  unseen,
  writerName,
  type APIError,
  type ClientRef,
  type Session,
} from './api';
import { AttachStream } from './attach';
import { keySequence, modifyTextInput, shortcutSequence, type Modifiers } from './keys';
import { SessionStore } from './sessions';
import { TERMINAL_FONT, TERMINAL_THEME } from './theme';

type ControlState = 'connecting' | 'read' | 'write' | 'ended';

const params = new URLSearchParams(location.search);
const sessionId = params.get('s') ?? '';
const clientId = `win-${Math.random().toString(36).slice(2)}`;
const channel = new BroadcastChannel('wisp-web-v1');
const LABEL = 'web';

const nameEl = document.getElementById('session-name')!;
const idEl = document.getElementById('session-id')!;
const titleEl = document.getElementById('session-title')!;
const dotEl = document.getElementById('window-dot')!;
const pill = document.getElementById('control-pill')!;
const controlLabel = document.getElementById('control-label')!;
const controlButton = document.getElementById('control-button') as HTMLButtonElement;
const dockButton = document.getElementById('dock-button') as HTMLButtonElement;
const keyToggle = document.getElementById('key-toggle') as HTMLButtonElement;
const keybar = document.getElementById('keybar')!;
const keyMore = document.getElementById('key-more') as HTMLButtonElement;
const keySheet = document.getElementById('key-sheet')!;
const keySheetClose = document.getElementById('key-sheet-close') as HTMLButtonElement;
const terminalEl = document.getElementById('terminal')!;
const overlay = document.getElementById('terminal-overlay')!;
const overlayText = document.getElementById('overlay-text')!;
const retryButton = document.getElementById('overlay-retry') as HTMLButtonElement;
const statusCommand = document.getElementById('status-command')!;
const statusCwd = document.getElementById('status-cwd')!;
const statusSize = document.getElementById('status-size')!;
const toasts = document.getElementById('toasts')!;

let control: ControlState = 'connecting';
let info: Session | null = null;
let myClient = '';
let writer: ClientRef | undefined;
/** The server's terminal size, which a viewer shows. */
let serverSize = { cols: 0, rows: 0 };
let hiddenInput = false;
let ended = false;
let closing = false;
/** Take the writer role on (re)connect: on first open when it is free, and after a reconnect if this window had it. */
let wantWrite = true;
let pendingAcquire = 0;
let resizeTimer: ReturnType<typeof setTimeout> | undefined;
let heartbeat: ReturnType<typeof setInterval> | undefined;
const encoder = new TextEncoder();
const modifiers: Modifiers = { ctrl: false, alt: false };
let keysVisible = false;

const term = new Terminal({
  cols: 100,
  rows: 30,
  fontFamily: TERMINAL_FONT,
  fontSize: 14,
  lineHeight: 1.18,
  letterSpacing: 0,
  theme: TERMINAL_THEME,
  cursorBlink: true,
  cursorStyle: 'block',
  scrollback: 6000,
  allowProposedApi: false,
  convertEol: false,
  disableStdin: true,
  scrollOnUserInput: true,
});
const fit = new FitAddon();
term.loadAddon(fit);

// xterm must never answer terminal queries on its own: a synthetic reply would be typed into the session as if the
// user had sent it, and the program's own terminal already answers.
function disableTerminalQueries(t: Terminal) {
  const swallow = () => true;
  t.parser.registerCsiHandler({ final: 'c' }, swallow);
  t.parser.registerCsiHandler({ prefix: '>', final: 'c' }, swallow);
  t.parser.registerCsiHandler({ prefix: '=', final: 'c' }, swallow);
  t.parser.registerCsiHandler({ final: 'n' }, swallow);
  t.parser.registerCsiHandler({ prefix: '?', final: 'n' }, swallow);
  t.parser.registerCsiHandler({ intermediates: '$', final: 'p' }, swallow);
  t.parser.registerCsiHandler({ prefix: '?', intermediates: '$', final: 'p' }, swallow);
  t.parser.registerCsiHandler({ prefix: '>', final: 'q' }, swallow);
  t.parser.registerCsiHandler({ final: 't' }, swallow);
  t.parser.registerEscHandler({ final: 'Z' }, swallow);
  const swallowQuery = (data: string) => data.includes('?');
  for (const osc of [4, 10, 11, 12, 52]) {
    t.parser.registerOscHandler(osc, swallowQuery);
  }
  t.parser.registerDcsHandler({ intermediates: '$', final: 'q' }, swallow);
  t.parser.registerDcsHandler({ intermediates: '+', final: 'q' }, swallow);
}
disableTerminalQueries(term);
term.open(terminalEl);

function toast(message: string, kind: 'info' | 'error' = 'info') {
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = message;
  toasts.append(el);
  setTimeout(() => el.remove(), kind === 'error' ? 7000 : 4200);
}

function setControl(next: ControlState) {
  control = next;
  pill.dataset.state = next;
  dotEl.dataset.state = next === 'write' ? 'write' : next === 'ended' ? 'ended' : 'read';
  term.options.disableStdin = next !== 'write';
  controlButton.disabled = false;
  if (next === 'write') {
    controlLabel.textContent = 'You have control';
    controlButton.textContent = 'Release';
    controlButton.hidden = false;
    term.focus();
  } else if (next === 'read') {
    const who = writerName(writer);
    controlLabel.textContent = writer ? `View only: ${who} is typing` : 'View only';
    controlButton.textContent = 'Take control';
    controlButton.hidden = Boolean(info?.policy?.read_only);
  } else if (next === 'ended') {
    controlLabel.textContent = 'Session ended';
    controlButton.hidden = true;
  } else {
    controlLabel.textContent = 'Connecting';
    controlButton.hidden = true;
  }
}

function showOverlay(text: string, retry = false) {
  overlay.hidden = false;
  overlayText.textContent = text;
  retryButton.hidden = !retry;
}

function hideOverlay() {
  overlay.hidden = true;
}

function showSize(cols: number, rows: number) {
  statusSize.textContent = `${cols}×${rows}`;
}

function sizeToServer() {
  const { cols, rows } = serverSize;
  if (cols >= 2 && rows >= 2 && (term.cols !== cols || term.rows !== rows)) term.resize(cols, rows);
  if (cols && rows) showSize(cols, rows);
}

function fitAndReport() {
  if (ended) return;
  if (control !== 'write') {
    sizeToServer();
    return;
  }
  const before = { cols: term.cols, rows: term.rows };
  try {
    fit.fit();
  } catch {
    return;
  }
  showSize(term.cols, term.rows);
  if (term.cols !== before.cols || term.rows !== before.rows || term.cols !== serverSize.cols || term.rows !== serverSize.rows) {
    stream.sendPlain({ type: 'resize', cols: term.cols, rows: term.rows });
  }
}

function scheduleFit() {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(fitAndReport, 70);
}

function applyInfo(next: Session) {
  info = next;
  const name = sessionDisplayName(next);
  document.title = `${name} — wisp`;
  nameEl.textContent = name;
  idEl.textContent = sessionLabel(next);
  const title = hiddenInput
    ? 'Input hidden'
    : next.terminal?.title || next.process?.foreground?.name || sessionCommand(next) || '—';
  titleEl.textContent = title;
  titleEl.title = next.terminal?.title ?? '';
  const command = sessionCommand(next);
  statusCommand.textContent = command || '—';
  statusCommand.title = command;
  const dir = sessionDir(next);
  statusCwd.textContent = shortPath(dir);
  statusCwd.title = dir;
  if (control === 'read') setControl('read');
}

function acquire(force: boolean) {
  try {
    fit.fit();
  } catch {
    // Keep the current size.
  }
  pendingAcquire = stream.send({ type: 'acquire', force, label: LABEL, cols: term.cols, rows: term.rows });
  controlLabel.textContent = 'Requesting control…';
  controlButton.disabled = true;
}

const ENDED_TEXT = 'The program has ended. If it is started again, it shows up here.';

function endSession(text: string) {
  // Ask for the writer role again if the program is started again while this window had it.
  wantWrite = control === 'write' || (ended && wantWrite);
  ended = true;
  setControl('ended');
  showOverlay(text, false);
}

const stream = new AttachStream(
  sessionId,
  { role: 'viewer', label: LABEL, history: 2000, respawn: true },
  {
    ready(f) {
      const previous = myClient;
      myClient = f.client;
      if (f.session) {
        applyInfo(f.session);
        writer = f.session.clients?.writer;
        serverSize = { cols: f.session.terminal?.cols ?? 0, rows: f.session.terminal?.rows ?? 0 };
        hiddenInput = Boolean(f.session.terminal?.hidden_input);
      }
      setControl('read');
      hideOverlay();
      sizeToServer();
      if (f.session?.process?.state === 'ended') {
        endSession(ENDED_TEXT);
        return;
      }
      // After a reconnect the server may still list this window's dropped connection as the writer; take the role
      // back from it rather than from anyone else.
      const stale = Boolean(previous) && writer?.id === previous;
      if (wantWrite && (!writer || stale) && !info?.policy?.read_only) acquire(stale);
      wantWrite = false;
      void acknowledge();
    },
    reset(f) {
      serverSize = { cols: f.cols, rows: f.rows };
      term.reset();
      if (f.cols >= 2 && f.rows >= 2) term.resize(f.cols, f.rows);
      showSize(f.cols, f.rows);
      if (control === 'write') scheduleFit();
    },
    data(bytes) {
      term.write(bytes);
    },
    resize(cols, rows) {
      serverSize = { cols, rows };
      if (control !== 'write') sizeToServer();
      else showSize(term.cols, term.rows);
    },
    writer(f) {
      writer = f.writer;
      const mine = f.writer?.id === myClient;
      if (f.id && f.id === pendingAcquire) pendingAcquire = 0;
      if (f.change === 'acquired' || (mine && control !== 'write')) {
        setControl('write');
        hideOverlay();
        scheduleFit();
      } else if (f.change === 'taken') {
        setControl('read');
        sizeToServer();
        toast(`${writerName(f.writer)} took over this session.`);
      } else if (f.change === 'released') {
        setControl('read');
        sizeToServer();
      } else if (control !== 'write') {
        setControl('read');
      }
    },
    mode(f) {
      hiddenInput = Boolean(f.hidden_input);
      if (info) applyInfo(info);
    },
    error(f) {
      const code = f.error.code ?? '';
      const message = f.error.message || code || 'The session refused the request.';
      if (f.id && f.id === pendingAcquire) {
        pendingAcquire = 0;
        setControl('read');
        if (code === 'busy') toast(`${writerName(writer)} is typing. Choose “Take control” to take over.`, 'error');
        else if (code === 'forbidden' || code === 'unauthorized') {
          toast('This token may only watch the session.', 'error');
          controlButton.hidden = true;
        } else if (code !== 'ended') toast(message, 'error');
        return;
      }
      if (code !== 'ended') toast(message, 'error');
    },
    exit() {
      endSession(ENDED_TEXT);
    },
    respawn(f) {
      ended = false;
      if (f.session) {
        applyInfo(f.session);
        writer = f.session.clients?.writer;
      }
      setControl('read');
      hideOverlay();
      if (wantWrite && !writer && !info?.policy?.read_only) acquire(false);
      wantWrite = false;
    },
    end(reason, err?: APIError) {
      if (reason === 'removed') {
        endSession('This session was removed. You can close the window.');
        return;
      }
      if (ended) return;
      if (reason === 'exited') endSession(ENDED_TEXT);
      else if (reason === 'detached') {
        setControl('read');
        showOverlay('Another client detached this window from the session.', true);
      } else if (reason === 'revoked') {
        setControl('read');
        showOverlay('The token for this session was revoked.', false);
      } else if (err?.status === 401 || err?.code === 'unauthorized') {
        setControl('read');
        showOverlay('This server needs an access token. Connect from the dashboard, then reconnect.', true);
      } else {
        setControl('read');
        showOverlay(err?.message ? `The stream ended: ${err.message}` : 'The stream ended.', true);
      }
    },
    retrying() {
      if (ended) return;
      if (control === 'write') wantWrite = true;
      setControl('connecting');
      showOverlay('Connection lost. Reconnecting…', true);
    },
  },
);

// Session details (title, directory, writer) between attach frames come from an events stream for this session.
const store = new SessionStore({
  session: sessionId,
  changed() {
    const s = store.sessions.get(sessionId);
    if (!s || ended) return;
    applyInfo(s);
    if (s.process?.state === 'ended') endSession(ENDED_TEXT);
  },
  gone(id, reason) {
    if (id === sessionId && reason === 'removed') endSession('This session was removed. You can close the window.');
  },
});

/** Marks the session's bells, notifications, and alert hits as seen, since someone is looking at it now. */
async function acknowledge() {
  if (!info || document.hidden) return;
  const u = unseen(info);
  if (!u.bells && !u.notifications && !u.hit) return;
  try {
    await request('POST', `${sessionPath(sessionId)}/ack`, {});
  } catch {
    // Watching needs no acknowledgment; a token without the role simply leaves the counters.
  }
}

function connect() {
  ended = false;
  wantWrite = true;
  writer = undefined;
  setControl('connecting');
  showOverlay('Attaching to session…', false);
  term.reset();
  stream.restart();
}

function dock() {
  if (closing) return;
  closing = true;
  channel.postMessage({ type: 'popout-close', id: sessionId, clientId });
  if (heartbeat) clearInterval(heartbeat);
  stream.stop();
  store.stop();
  window.close();
  setTimeout(() => {
    if (!window.closed) {
      closing = false;
      showOverlay('You can close this tab to dock the session back into the dashboard.', false);
    }
  }, 250);
}

function sendInputText(text: string) {
  if (control !== 'write' || !text) return;
  stream.sendInput(encoder.encode(text));
}

function updateModifierButtons() {
  for (const button of keybar.querySelectorAll<HTMLButtonElement>('[data-modifier]')) {
    const name = button.dataset.modifier as keyof Modifiers;
    button.setAttribute('aria-pressed', String(modifiers[name]));
  }
}

function clearModifiers() {
  if (!modifiers.ctrl && !modifiers.alt) return;
  modifiers.ctrl = false;
  modifiers.alt = false;
  updateModifierButtons();
}

function toggleModifier(name: keyof Modifiers) {
  modifiers[name] = !modifiers[name];
  updateModifierButtons();
  term.focus();
}

function requireWriter(): boolean {
  if (control === 'write') return true;
  toast('Take control to use the key bar.');
  return false;
}

function pressNamedKey(name: string) {
  if (!requireWriter()) return;
  const sequence = keySequence(name, modifiers, term.modes.applicationCursorKeysMode);
  if (!sequence) return;
  sendInputText(sequence);
  clearModifiers();
  term.focus();
}

function pressShortcut(name: string) {
  if (!requireWriter()) return;
  const sequence = shortcutSequence(name);
  if (!sequence) return;
  sendInputText(sequence);
  clearModifiers();
  setKeySheet(false);
  term.focus();
}

function setKeySheet(open: boolean) {
  keySheet.hidden = !open;
  keyMore.setAttribute('aria-expanded', String(open));
  if (!open) term.focus();
}

function setKeysVisible(visible: boolean) {
  keysVisible = visible;
  keybar.hidden = !visible;
  keyToggle.setAttribute('aria-pressed', String(visible));
  if (!visible) {
    keySheet.hidden = true;
    keyMore.setAttribute('aria-expanded', 'false');
  }
  try {
    localStorage.setItem('wisp-web-keybar', visible ? '1' : '0');
  } catch {
    // Storage can be unavailable in private contexts.
  }
  scheduleFit();
}

term.onData((data) => {
  if (control !== 'write') return;
  if (data === '\x1b[I' || data === '\x1b[O') {
    sendInputText(data);
    return;
  }
  if (modifiers.ctrl || modifiers.alt) {
    sendInputText(modifyTextInput(data, modifiers));
    clearModifiers();
    return;
  }
  sendInputText(data);
});

term.onBinary((data) => {
  if (control !== 'write') return;
  clearModifiers();
  const bytes = new Uint8Array(data.length);
  for (let i = 0; i < data.length; i++) bytes[i] = data.charCodeAt(i) & 0xff;
  stream.sendInput(bytes);
});

controlButton.addEventListener('click', () => {
  if (control === 'write') {
    stream.send({ type: 'release' });
    return;
  }
  acquire(true);
});

dockButton.addEventListener('click', dock);
retryButton.addEventListener('click', connect);

keyToggle.addEventListener('click', () => {
  setKeysVisible(!keysVisible);
  term.focus();
});

function keepTerminalFocus(event: Event) {
  if ((event.target as HTMLElement).closest('button')) event.preventDefault();
}

keybar.addEventListener('pointerdown', keepTerminalFocus);
keybar.addEventListener('click', (event) => {
  const button = (event.target as HTMLElement).closest<HTMLButtonElement>('button');
  if (!button) return;
  if (button.dataset.modifier) {
    toggleModifier(button.dataset.modifier as keyof Modifiers);
  } else if (button.id === 'key-more') {
    setKeySheet(keySheet.hidden !== false);
  } else if (button.dataset.key) {
    pressNamedKey(button.dataset.key);
  }
});

keySheet.addEventListener('pointerdown', keepTerminalFocus);
keySheet.addEventListener('click', (event) => {
  const button = (event.target as HTMLElement).closest<HTMLButtonElement>('button');
  if (!button) return;
  if (button === keySheetClose) {
    setKeySheet(false);
  } else if (button.dataset.key) {
    pressNamedKey(button.dataset.key);
    setKeySheet(false);
  } else if (button.dataset.shortcut) {
    pressShortcut(button.dataset.shortcut);
  }
});

channel.onmessage = (event) => {
  const msg = event.data;
  if (!msg || msg.id !== sessionId) return;
  if (msg.type === 'dock') dock();
  else if (msg.type === 'focus') window.focus();
};

window.addEventListener('keydown', (event) => {
  if (event.key === 'Escape' && !keySheet.hidden) {
    event.preventDefault();
    setKeySheet(false);
    return;
  }
  if (event.ctrlKey && event.shiftKey && event.code === 'KeyD') {
    event.preventDefault();
    dock();
  }
});

window.addEventListener('resize', scheduleFit);
new ResizeObserver(scheduleFit).observe(terminalEl);
document.addEventListener('visibilitychange', () => void acknowledge());
window.addEventListener('focus', () => void acknowledge());

window.addEventListener('pagehide', () => {
  channel.postMessage({ type: 'popout-close', id: sessionId, clientId });
  if (heartbeat) clearInterval(heartbeat);
  stream.stop();
  store.stop();
});

const storedKeys = (() => {
  try {
    return localStorage.getItem('wisp-web-keybar');
  } catch {
    return null;
  }
})();
const touchDefault = matchMedia('(pointer: coarse)').matches || navigator.maxTouchPoints > 0 || innerWidth <= 700;
setKeysVisible(storedKeys === null ? touchDefault : storedKeys === '1');

if (!sessionId) {
  setControl('ended');
  showOverlay('No session was selected.', false);
} else {
  channel.postMessage({ type: 'popout-open', id: sessionId, clientId });
  heartbeat = setInterval(() => {
    channel.postMessage({ type: 'popout-open', id: sessionId, clientId });
  }, 2000);
  setControl('connecting');
  showOverlay('Attaching to session…', false);
  stream.start();
  void store.start();
}
