import './csp';
import './style.css';
import {
  formatAge,
  formatIdle,
  isRunning,
  needsAttention,
  outputIdle,
  sessionCommand,
  sessionDir,
  sessionDisplayName,
  sessionLabel,
  sessionSubtitle,
  setToken,
  shortPath,
  startedAt,
  token,
  tokenProblem,
  unseen,
  uptime,
  writerName,
  type ID,
  type Session,
} from './api';
import { AttachStream } from './attach';
import { SessionStore, type StoreState } from './sessions';
import { ThumbScreen } from './thumb';
import { TERMINAL_THEME } from './theme';

interface Thumb {
  screen: ThumbScreen;
  stream: AttachStream;
  observer: ResizeObserver;
}

interface ExternalWindow {
  clients: Map<string, number>;
  win: Window | null;
}

type SortMode = 'activity' | 'name' | 'newest' | 'number';

const IDLE_MS = 120_000;

const grid = document.getElementById('grid') as HTMLElement;
const empty = document.getElementById('empty') as HTMLElement;
const summary = document.getElementById('summary') as HTMLElement;
const search = document.getElementById('search') as HTMLInputElement;
const sort = document.getElementById('sort') as HTMLSelectElement;
const connection = document.getElementById('connection') as HTMLElement;
const connectionLabel = document.getElementById('connection-label') as HTMLElement;
const searchKey = document.getElementById('search-key') as HTMLElement;

if (/Mac|iPhone|iPad/.test(navigator.platform)) searchKey.textContent = '⌘K';
const toasts = document.getElementById('toasts') as HTMLElement;
const template = document.getElementById('card-template') as HTMLTemplateElement;
const login = document.getElementById('login') as HTMLDialogElement;
const loginForm = document.getElementById('login-form') as HTMLFormElement;
const loginToken = document.getElementById('login-token') as HTMLInputElement;
const loginText = document.getElementById('login-text') as HTMLElement;
const loginError = document.getElementById('login-error') as HTMLElement;

const thumbs = new Map<ID, Thumb>();
const visibleCards = new Set<ID>();
const external = new Map<ID, ExternalWindow>();
const channel = new BroadcastChannel('wisp-web-v1');
const clientId = `dash-${Math.random().toString(36).slice(2)}`;

const store = new SessionStore({
  changed: render,
  state: setStoreState,
});

function toast(message: string, kind: 'info' | 'error' = 'info') {
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = message;
  toasts.append(el);
  setTimeout(() => el.remove(), kind === 'error' ? 6500 : 4000);
}

// The connection indicator shows only while the page is not connected; a working connection needs no badge.
function setConnection(state: 'connecting' | 'live' | 'error', label: string) {
  connection.dataset.state = state;
  connection.hidden = state === 'live';
  connectionLabel.textContent = label;
}

function setStoreState(state: StoreState, detail?: string) {
  switch (state) {
    case 'connecting':
      setConnection('connecting', 'Connecting');
      break;
    case 'live':
      setConnection('live', 'Live');
      break;
    case 'retrying':
      setConnection('error', 'Reconnecting');
      break;
    case 'error':
      setConnection('error', 'Server unreachable');
      if (detail) connection.title = detail;
      break;
    case 'unauthorized':
      setConnection('error', 'Token needed');
      showLogin(
        token()
          ? 'The server refused this token or login. Enter another token, or log in again with the web command.'
          : '',
      );
      break;
  }
}

function showLogin(problem: string) {
  loginText.textContent =
    store.server?.listener === 'token' || token()
      ? 'This server needs an access token to show its sessions.'
      : 'The server refused access. Enter an access token for its sessions.';
  loginError.textContent = problem;
  loginToken.value = '';
  if (!login.open) login.showModal();
  loginToken.focus();
}

loginForm.addEventListener('submit', (event) => {
  event.preventDefault();
  const value = loginToken.value.trim();
  const problem = tokenProblem(value);
  if (problem) {
    loginError.textContent = problem;
    return;
  }
  setToken(value);
  login.close();
  restartPreviews();
  void store.start();
});

function sessions(): Session[] {
  return [...store.sessions.values()].filter(isRunning);
}

function searchText(s: Session): string {
  return [
    s.name,
    s.terminal?.title,
    sessionCommand(s),
    sessionDir(s),
    s.shell?.last_line,
    s.number ? `#${s.number} ${s.number}` : '',
    s.process?.foreground?.name,
  ]
    .join(' ')
    .toLowerCase();
}

function byNumber(a: Session, b: Session): number {
  return (a.number ?? 0) - (b.number ?? 0) || a.id.localeCompare(b.id);
}

function filteredSorted(list: Session[]): Session[] {
  const q = search.value.trim().toLowerCase();
  const out = q ? list.filter((s) => searchText(s).includes(q)) : [...list];
  const mode = sort.value as SortMode;
  out.sort((a, b) => {
    if (mode === 'name') return sessionDisplayName(a).localeCompare(sessionDisplayName(b)) || byNumber(a, b);
    if (mode === 'newest') return startedAt(b) - startedAt(a) || byNumber(b, a);
    if (mode === 'number') return byNumber(a, b);
    const aa = (needsAttention(a) ? 0 : 1) * 1e15 + Math.min(outputIdle(a), 1e14);
    const bb = (needsAttention(b) ? 0 : 1) * 1e15 + Math.min(outputIdle(b), 1e14);
    return aa - bb || byNumber(a, b);
  });
  return out;
}

function cardFor(id: ID): HTMLElement | null {
  for (const card of grid.children as HTMLCollectionOf<HTMLElement>) if (card.dataset.id === id) return card;
  return null;
}

// Previews attach only while their card is on screen, so a long list costs no streams for cards nobody sees.
const onScreen = new IntersectionObserver(
  (entries) => {
    for (const e of entries) {
      const id = (e.target as HTMLElement).dataset.id;
      if (!id) continue;
      if (e.isIntersecting) visibleCards.add(id);
      else visibleCards.delete(id);
    }
    syncPreviews();
  },
  { rootMargin: '200px' },
);

function wantsPreview(s: Session, card: HTMLElement): boolean {
  return !card.hidden && !external.has(s.id) && !(s.locked && !s.process) && visibleCards.has(s.id);
}

function startPreview(s: Session, card: HTMLElement): Thumb {
  const canvas = card.querySelector('canvas') as HTMLCanvasElement;
  const screen = new ThumbScreen(s.terminal?.cols || 80, s.terminal?.rows || 24);
  screen.setTheme(TERMINAL_THEME);
  screen.attach(canvas);
  const stream = new AttachStream(
    s.id,
    { role: 'preview', label: 'web preview' },
    {
      reset: (f) => screen.reset(f.cols, f.rows),
      data: (bytes) => screen.write(bytes),
      resize: (cols, rows) => screen.resize(cols, rows),
      end: (reason, err) => {
        if (reason === 'exited') return;
        screen.message(err ? `Preview unavailable: ${err.message}` : `Preview ended (${reason})`);
      },
    },
  );
  const observer = new ResizeObserver(() => screen.paint());
  observer.observe(canvas);
  stream.start();
  const thumb: Thumb = { screen, stream, observer };
  thumbs.set(s.id, thumb);
  return thumb;
}

function stopPreview(id: ID) {
  const thumb = thumbs.get(id);
  if (!thumb) return;
  thumb.stream.stop();
  thumb.observer.disconnect();
  thumb.screen.destroy();
  thumbs.delete(id);
}

function syncPreviews() {
  const live = new Map(sessions().map((s) => [s.id, s]));
  for (const id of [...thumbs.keys()]) {
    const s = live.get(id);
    const card = cardFor(id);
    if (!s || !card || !wantsPreview(s, card)) stopPreview(id);
  }
  for (const s of live.values()) {
    const card = cardFor(s.id);
    if (card && !thumbs.has(s.id) && wantsPreview(s, card)) startPreview(s, card);
  }
}

function restartPreviews() {
  for (const id of [...thumbs.keys()]) stopPreview(id);
  syncPreviews();
}

function createCard(s: Session): HTMLElement {
  const card = template.content.firstElementChild!.cloneNode(true) as HTMLElement;
  const id = s.id;
  card.dataset.id = id;
  card.addEventListener('click', (event) => {
    if ((event.target as HTMLElement).closest('button')) return;
    openWindow(id);
  });
  card.querySelector('.takeover')!.addEventListener('click', (event) => {
    event.stopPropagation();
    openWindow(id);
  });
  card.querySelector('.focus-window')!.addEventListener('click', (event) => {
    event.stopPropagation();
    focusWindow(id);
  });
  card.querySelector('.dock-window')!.addEventListener('click', (event) => {
    event.stopPropagation();
    dockWindow(id);
  });
  onScreen.observe(card);
  return card;
}

function setText(card: HTMLElement, selector: string, text: string, title?: string) {
  const el = card.querySelector<HTMLElement>(selector)!;
  el.textContent = text;
  if (title !== undefined) el.title = title;
}

function updateCard(card: HTMLElement, s: Session) {
  const away = external.has(s.id);
  const attention = needsAttention(s);
  const idle = outputIdle(s) > IDLE_MS;
  const locked = Boolean(s.locked && !s.process);
  card.dataset.away = String(away);
  card.dataset.attention = String(attention && !away);
  card.dataset.locked = String(locked);
  card.dataset.activity = away ? 'away' : attention ? 'attention' : idle ? 'idle' : 'live';

  const name = sessionDisplayName(s);
  const subtitle = sessionSubtitle(s);
  const lastLine = s.shell?.last_line ?? '';
  const dir = sessionDir(s);
  setText(card, '.session-name', name);
  setText(card, '.session-id', sessionLabel(s));
  setText(card, '.session-size', s.terminal ? `${s.terminal.cols ?? 0}×${s.terminal.rows ?? 0}` : '');
  setText(card, '.session-title', subtitle, subtitle);
  setText(card, '.session-line', s.terminal?.hidden_input ? 'Input is hidden' : lastLine || ' ', lastLine);
  setText(card, '.cwd', shortPath(dir), dir);
  setText(card, '.age', locked ? '' : `up ${formatAge(uptime(s))}`);
  setText(card, '.activity', locked ? '' : formatIdle(outputIdle(s)));
  const chip = card.querySelector<HTMLElement>('.state-chip')!;
  chip.textContent = away ? 'In a window' : attention ? 'Needs attention' : '';
  chip.hidden = chip.textContent === '';

  const badges = card.querySelector<HTMLElement>('.preview-badges')!;
  badges.replaceChildren();
  const addBadge = (text: string, cls = '') => {
    const b = document.createElement('span');
    b.className = `badge ${cls}`;
    b.textContent = text;
    badges.append(b);
  };
  const u = unseen(s);
  const writer = s.clients?.writer;
  if (locked) addBadge('Locked');
  if (writer) addBadge(`${writerName(writer)} has control`, 'writer');
  if (u.flag) addBadge(u.flag, 'bell');
  if (u.bells > 0) addBadge(u.bells === 1 ? 'New bell' : `${u.bells} new bells`, 'bell');
  if (u.notifications > 0) addBadge('New notification', 'bell');
  if (u.hit) addBadge('Alert matched', 'bell');
  if (s.policy?.read_only) addBadge('Read-only');
  const viewers = s.clients?.viewers ?? 0;
  if (viewers > 0) addBadge(`${viewers} viewer${viewers === 1 ? '' : 's'}`);

  card.querySelector('.away-panel p')!.textContent = s.name
    ? `${s.name} is open in a window`
    : 'Session is open in a window';
}

function render() {
  const all = sessions();
  const visible = filteredSorted(all);
  const ids = new Set(all.map((s) => s.id));
  const shown = new Set(visible.map((s) => s.id));
  for (const card of [...grid.children] as HTMLElement[]) {
    if (!ids.has(card.dataset.id ?? '')) {
      onScreen.unobserve(card);
      visibleCards.delete(card.dataset.id ?? '');
      card.remove();
    }
  }
  for (const s of all) {
    let card = cardFor(s.id);
    if (!card) {
      card = createCard(s);
      grid.append(card);
    }
    card.hidden = !shown.has(s.id);
    updateCard(card, s);
  }
  const current = ([...grid.children] as HTMLElement[]).filter((c) => !c.hidden).map((c) => c.dataset.id);
  if (current.length !== visible.length || current.some((id, i) => id !== visible[i].id)) {
    for (const s of visible) {
      const card = cardFor(s.id);
      if (card) grid.append(card);
    }
  }
  syncPreviews();

  const running = all.length;
  const active = all.filter((s) => outputIdle(s) < IDLE_MS).length;
  summary.textContent =
    running === 0 ? '' : `${running} session${running === 1 ? '' : 's'}, ${active} with recent output`;
  empty.hidden = running !== 0;
  grid.hidden = running === 0;
}

function openWindow(id: ID) {
  if (external.has(id)) {
    focusWindow(id);
    return;
  }
  const s = store.sessions.get(id);
  if (s?.locked && !s.process) {
    toast('This session is locked. Connect with a token that may see it.', 'error');
    return;
  }
  const win = window.open(`/window.html?s=${encodeURIComponent(id)}`, `wisp-session-${id}`, 'popup=yes,width=1120,height=720');
  if (!win) {
    toast('The browser blocked the session window. Allow pop-ups for this site, then try again.', 'error');
    return;
  }
  external.set(id, { clients: new Map(), win });
  render();
  win.focus();
}

function focusWindow(id: ID) {
  const entry = external.get(id);
  if (entry?.win && !entry.win.closed) {
    entry.win.focus();
    return;
  }
  channel.postMessage({ type: 'focus', id, from: clientId });
}

function dockWindow(id: ID) {
  const entry = external.get(id);
  channel.postMessage({ type: 'dock', id, from: clientId });
  if (entry?.win && !entry.win.closed) entry.win.close();
  external.delete(id);
  render();
}

channel.onmessage = (event) => {
  const msg = event.data;
  if (!msg || typeof msg.id !== 'string') return;
  if (msg.type === 'popout-open') {
    let entry = external.get(msg.id);
    if (!entry) {
      entry = { clients: new Map(), win: null };
      external.set(msg.id, entry);
    }
    entry.clients.set(String(msg.clientId), Date.now());
    render();
  } else if (msg.type === 'popout-close') {
    const entry = external.get(msg.id);
    if (!entry) return;
    entry.clients.delete(String(msg.clientId));
    if (entry.clients.size === 0) external.delete(msg.id);
    render();
  }
};

// Forget windows that closed without saying so, and refresh the relative times on the cards.
setInterval(() => {
  const now = Date.now();
  for (const [id, entry] of external) {
    if (entry.win?.closed) entry.win = null;
    for (const [cid, seen] of entry.clients) {
      if (now - seen > 6000) entry.clients.delete(cid);
    }
    if (!entry.win && entry.clients.size === 0) external.delete(id);
  }
  render();
}, 1500);

search.addEventListener('input', render);
sort.addEventListener('change', render);
document.addEventListener('keydown', (event) => {
  if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
    event.preventDefault();
    search.focus();
    search.select();
  } else if (event.key === 'Escape' && document.activeElement === search) {
    search.value = '';
    render();
    search.blur();
  }
});

render();
void store.start();
