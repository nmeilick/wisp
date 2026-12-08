// The parts of the wisp wire API (docs/api.md) the web UI uses: REST requests, WebSocket streams with the wisp.v1
// subprotocol, the frames they carry, and the session object.

export type ID = string;

export interface ClientRef {
  id: ID;
  label?: string;
}

export interface Session {
  id: ID;
  number?: number;
  name?: string;
  group?: string;
  member?: string;
  locked?: boolean;
  created?: string;
  process?: {
    state?: string;
    transport?: string;
    argv?: string[];
    dir?: string;
    started?: string;
    ended?: string;
    exit?: { code?: number; signal?: string; ended_by?: string };
    foreground?: { pgid?: number; name?: string };
  };
  terminal?: {
    cols?: number;
    rows?: number;
    title?: string;
    dir?: { path?: string; host?: string };
    alt_screen?: boolean;
    hidden_input?: boolean | null;
  };
  activity?: {
    seq?: number;
    offset?: number;
    last_output?: string;
    last_change?: string;
    last_input?: string;
  };
  attention?: {
    flag?: string;
    bells?: number;
    notifications?: number;
    hit?: number;
    seen?: { seq?: number; bells?: number; notifications?: number; hit?: number };
  };
  shell?: { state?: string; last_line?: string; last_exit?: number | null };
  policy?: { read_only?: boolean };
  clients?: { writer?: ClientRef; viewers?: number; previews?: number };
}

/** The sections of a session object; an upsert replaces the ones it names. Every other member is top-level. */
const SECTIONS = new Set([
  'process',
  'terminal',
  'activity',
  'attention',
  'recording',
  'shell',
  'policy',
  'clients',
  'over',
]);

export interface APIErrorBody {
  class?: string;
  code?: string;
  message?: string;
  need?: string;
}

export interface Discovery {
  product?: string;
  version?: string;
  listener?: string;
  features?: string[];
}

export type ServerFrame =
  | { type: 'ready'; client: ID; role?: string; session?: Session }
  | {
      type: 'reset';
      cols: number;
      rows: number;
      alt_screen?: boolean;
      offset: number;
      seq: number;
      redraw: number;
      history?: number;
      resync?: boolean;
    }
  | { type: 'resize'; cols: number; rows: number; seq: number }
  | { type: 'writer'; change: 'acquired' | 'released' | 'taken' | 'changed'; writer?: ClientRef; id?: number }
  | { type: 'mode'; alt_screen?: boolean; hidden_input?: boolean | null }
  | { type: 'exit'; code?: number; signal?: string; ended_by?: string }
  | { type: 'respawn'; seq: number; offset: number; session?: Session }
  | { type: 'error'; id?: number; error: APIErrorBody }
  | { type: 'end'; reason: string; error?: APIErrorBody }
  | { type: 'upsert'; cursor: string; id: ID; sections: string[]; session: Session }
  | { type: 'gone'; cursor: string; id: ID; reason: string }
  | { type: 'happened'; cursor: string; id: ID; kind: string }
  | { type: 'synced'; cursor: string }
  | { type: 'resync'; missed?: number }
  | { type: 'pong'; id?: number };

export type Message =
  | { kind: 'frame'; frame: ServerFrame }
  /** offset is where an output frame's bytes end in the session's raw output, when the server sent it. */
  | { kind: 'output'; data: Uint8Array; offset?: number }
  | { kind: 'redraw' | 'input'; data: Uint8Array };

const KIND_OUTPUT = 0x01;
const KIND_INPUT = 0x02;
const KIND_REDRAW = 0x03;
const KIND_OFFSET = 0x40;
const KIND_TIMESTAMPED = 0x80;

/** A failed request, with the error body of docs/api.md section 2. */
export class APIError extends Error {
  readonly status: number;
  readonly code: string;
  readonly class: string;

  constructor(status: number, body: APIErrorBody | undefined) {
    super(body?.message || `request failed with HTTP ${status}`);
    this.status = status;
    this.code = body?.code ?? '';
    this.class = body?.class ?? '';
  }
}

const TOKEN_KEY = 'wisp-web-token';

/** The access token this tab presents, or "" for none. It lives in session storage, never in URLs. */
export function token(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

export function setToken(value: string) {
  try {
    if (value) sessionStorage.setItem(TOKEN_KEY, value);
    else sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // Without storage the token cannot be kept; requests go out without it.
  }
}

/**
 * Reports why a token cannot be used, or "" when it can. Browsers send stream credentials in the
 * Sec-WebSocket-Protocol header, which takes only HTTP token characters.
 */
export function tokenProblem(value: string): string {
  if (!value) return 'Enter a token.';
  if (value.length > 512) return 'The token is longer than 512 characters.';
  if (!/^[0-9A-Za-z!#$%&'*+\-.^_`|~]+$/.test(value)) {
    return 'Browsers can only send tokens made of letters, digits, and !#$%&\'*+-.^_`|~.';
  }
  return '';
}

/** Sends a REST request to the API on this page's origin and returns the decoded answer (undefined for 204). */
export async function request<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' };
  const t = token();
  if (t) headers.Authorization = `Bearer ${t}`;
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const res = await fetch(path, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    cache: 'no-store',
    credentials: 'same-origin',
    signal,
  });
  if (res.status === 204) return undefined as T;
  let data: unknown;
  try {
    data = await res.json();
  } catch {
    data = undefined;
  }
  if (!res.ok) throw new APIError(res.status, (data as { error?: APIErrorBody } | undefined)?.error);
  return data as T;
}

/** The path of a session's resources. */
export function sessionPath(id: ID): string {
  return `/v1/sessions/${encodeURIComponent(id)}`;
}

/** Opens a stream on this page's origin. The credential travels in the subprotocol list, never in the URL. */
export function openStream(path: string, query: Record<string, string | number | boolean | undefined>): WebSocket {
  const params = new URLSearchParams();
  for (const [k, v] of Object.entries(query)) {
    if (v !== undefined && v !== false && v !== '') params.append(k, String(v));
  }
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const qs = params.toString();
  const url = `${proto}//${location.host}${path}${qs ? `?${qs}` : ''}`;
  const protocols = ['wisp.v1'];
  const t = token();
  if (t && !tokenProblem(t)) protocols.push(`auth.${t}`);
  const ws = new WebSocket(url, protocols);
  ws.binaryType = 'arraybuffer';
  return ws;
}

/** Decodes one stream message; unknown binary kinds and malformed frames give null. */
export function decode(data: unknown): Message | null {
  if (typeof data === 'string') {
    try {
      const frame = JSON.parse(data) as ServerFrame;
      return frame && typeof frame.type === 'string' ? { kind: 'frame', frame } : null;
    } catch {
      return null;
    }
  }
  if (!(data instanceof ArrayBuffer) || data.byteLength < 1) return null;
  const bytes = new Uint8Array(data);
  const kind = bytes[0];
  let start = 1;
  if (kind & KIND_TIMESTAMPED) start += 8;
  let offset: number | undefined;
  if (kind & KIND_OFFSET) {
    if (bytes.length < start + 8) return null;
    offset = Number(new DataView(data, start, 8).getBigUint64(0));
    start += 8;
  }
  if (bytes.length < start) return null;
  const payload = bytes.subarray(start);
  switch (kind & ~(KIND_TIMESTAMPED | KIND_OFFSET)) {
    case KIND_OUTPUT:
      return { kind: 'output', data: payload, offset };
    case KIND_REDRAW:
      return { kind: 'redraw', data: payload };
    case KIND_INPUT:
      return { kind: 'input', data: payload };
    default:
      return null;
  }
}

/** Encodes writer input as a binary input frame. */
export function inputFrame(bytes: Uint8Array): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(bytes.length + 1);
  out[0] = KIND_INPUT;
  out.set(bytes, 1);
  return out;
}

/** Applies an upsert to a client's copy of a session: top-level members and the named sections replace the old. */
export function mergeSession(old: Session | undefined, sections: string[], update: Session): Session {
  const out: Record<string, unknown> = {};
  const prev = (old ?? {}) as unknown as Record<string, unknown>;
  const next = update as unknown as Record<string, unknown>;
  for (const k of SECTIONS) if (k in prev) out[k] = prev[k];
  for (const [k, v] of Object.entries(next)) if (!SECTIONS.has(k)) out[k] = v;
  for (const k of sections) {
    if (k in next) out[k] = next[k];
    else delete out[k];
  }
  return out as unknown as Session;
}

export function isRunning(s: Session): boolean {
  const state = s.process?.state;
  return s.locked === true || state === 'running' || state === 'pending';
}

function since(iso: string | undefined): number {
  if (!iso) return Number.POSITIVE_INFINITY;
  const t = Date.parse(iso);
  return Number.isFinite(t) ? Math.max(0, Date.now() - t) : Number.POSITIVE_INFINITY;
}

/** Milliseconds since the session last wrote output. */
export function outputIdle(s: Session): number {
  return since(s.activity?.last_output ?? s.process?.started);
}

/** Milliseconds since the program started. */
export function uptime(s: Session): number {
  return since(s.process?.started ?? s.created);
}

export function startedAt(s: Session): number {
  const t = Date.parse(s.process?.started ?? s.created ?? '');
  return Number.isFinite(t) ? t : 0;
}

export function sessionDir(s: Session): string {
  return s.terminal?.dir?.path || s.process?.dir || '';
}

export function sessionCommand(s: Session): string {
  return (s.process?.argv ?? []).join(' ');
}

export function sessionDisplayName(s: Session): string {
  return s.name || (s.number ? `session ${s.number}` : s.id);
}

export function sessionLabel(s: Session): string {
  return s.number ? `#${s.number}` : '';
}

export function sessionSubtitle(s: Session): string {
  if (s.locked && !s.process) return 'Locked: needs a token';
  if (s.terminal?.hidden_input) return 'Input hidden';
  return s.terminal?.title || s.process?.foreground?.name || sessionCommand(s) || '—';
}

export function writerName(w: ClientRef | undefined): string {
  if (!w) return '';
  return w.label || 'another client';
}

/** The attention a person has not acknowledged yet. */
export function unseen(s: Session) {
  const a = s.attention ?? {};
  const seen = a.seen ?? {};
  return {
    flag: a.flag ?? '',
    bells: Math.max(0, (a.bells ?? 0) - (seen.bells ?? 0)),
    notifications: Math.max(0, (a.notifications ?? 0) - (seen.notifications ?? 0)),
    hit: (a.hit ?? 0) > (seen.hit ?? 0),
  };
}

export function needsAttention(s: Session): boolean {
  const u = unseen(s);
  return Boolean(u.flag) || u.bells > 0 || u.notifications > 0 || u.hit;
}

export function formatAge(ms: number): string {
  if (!Number.isFinite(ms)) return '—';
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${m % 60}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

export function formatIdle(ms: number): string {
  if (!Number.isFinite(ms)) return 'no output';
  if (ms < 2000) return 'now';
  if (ms < 60_000) return `${Math.floor(ms / 1000)}s ago`;
  if (ms < 3_600_000) return `${Math.floor(ms / 60_000)}m ago`;
  if (ms < 86_400_000) return `${Math.floor(ms / 3_600_000)}h ago`;
  return `${Math.floor(ms / 86_400_000)}d ago`;
}

export function shortPath(path: string): string {
  if (!path) return '—';
  const home = '/home/';
  if (path.startsWith(home)) {
    const rest = path.slice(home.length);
    const slash = rest.indexOf('/');
    return slash === -1 ? '~' : `~${rest.slice(slash)}`;
  }
  return path;
}
