// A live table of sessions. It follows the events stream (docs/api.md section 7.7) and resumes it from the last cursor
// after a dropped connection; a server without the events feature is polled instead.

import { APIError, decode, mergeSession, openStream, request, sessionPath, type Discovery, type ID, type Session } from './api';

export type StoreState = 'connecting' | 'live' | 'retrying' | 'unauthorized' | 'error';

export interface StoreOptions {
  /** Follow only this session. */
  session?: ID;
  /** Called after the table changed. */
  changed(): void;
  /** Called when the connection state changes; detail explains errors. */
  state?(state: StoreState, detail?: string): void;
  /** Called with discrete events such as bells. */
  happened?(id: ID, kind: string): void;
  /** Called when a followed session leaves the table. */
  gone?(id: ID, reason: string): void;
}

const POLL_MS = 2000;

export class SessionStore {
  readonly sessions = new Map<ID, Session>();
  private ws: WebSocket | null = null;
  private cursor = '';
  private staging: Map<ID, Session> | null = null;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private attempt = 0;
  private stopped = true;
  private discovery: Discovery | null = null;
  /** Counts starts, so an earlier start still waiting for its requests gives up. */
  private gen = 0;

  constructor(private readonly o: StoreOptions) {}

  /** The discovery answer of the server, once start has fetched it. */
  get server(): Discovery | null {
    return this.discovery;
  }

  async start() {
    this.stop();
    this.stopped = false;
    const gen = ++this.gen;
    this.o.state?.('connecting');
    try {
      this.discovery = await request<Discovery>('GET', '/v1');
      // A cheap authorized request tells a missing token apart from a broken connection; streams cannot.
      await request('GET', this.o.session ? sessionPath(this.o.session) : '/v1/sessions');
    } catch (err) {
      if (this.stopped || gen !== this.gen) return;
      if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
        this.stopped = true;
        this.o.state?.('unauthorized', err.message);
        return;
      }
      if (err instanceof APIError && err.status === 404 && this.o.session) {
        this.sessions.clear();
        this.o.changed();
        this.o.gone?.(this.o.session, 'removed');
        this.o.state?.('live');
        return;
      }
      this.retry(err instanceof Error ? err.message : String(err));
      return;
    }
    if (this.stopped || gen !== this.gen) return;
    if (this.discovery.features?.includes('events')) this.connect();
    else void this.poll(gen);
  }

  stop() {
    this.stopped = true;
    clearTimeout(this.timer);
    const ws = this.ws;
    this.ws = null;
    if (ws?.readyState === WebSocket.OPEN) {
      try {
        ws.send(JSON.stringify({ type: 'close' }));
      } catch {
        // Closing anyway.
      }
    }
    ws?.close(1000);
  }

  private connect() {
    const ws = openStream('/v1/events', { sessions: this.o.session, since: this.cursor || undefined });
    this.ws = ws;
    if (!this.cursor) this.staging = new Map();
    let opened = false;
    ws.onmessage = (event) => {
      if (this.ws !== ws) return;
      const msg = decode(event.data);
      if (!msg || msg.kind !== 'frame') return;
      const f = msg.frame;
      switch (f.type) {
        case 'ready':
          opened = true;
          this.attempt = 0;
          if (!this.staging) this.o.state?.('live');
          break;
        case 'upsert': {
          this.cursor = f.cursor;
          const table = this.staging ?? this.sessions;
          table.set(f.id, mergeSession(table.get(f.id), f.sections, f.session));
          if (!this.staging) this.o.changed();
          break;
        }
        case 'gone':
          this.cursor = f.cursor;
          (this.staging ?? this.sessions).delete(f.id);
          if (!this.staging) {
            this.o.changed();
            this.o.gone?.(f.id, f.reason);
          }
          break;
        case 'happened':
          this.cursor = f.cursor;
          if (!this.staging) this.o.happened?.(f.id, f.kind);
          break;
        case 'synced':
          this.cursor = f.cursor;
          if (this.staging) {
            const before = new Set(this.sessions.keys());
            this.sessions.clear();
            for (const [id, s] of this.staging) this.sessions.set(id, s);
            this.staging = null;
            for (const id of before) if (!this.sessions.has(id)) this.o.gone?.(id, 'removed');
            this.o.changed();
          }
          this.o.state?.('live');
          break;
        case 'resync':
          this.staging = new Map();
          break;
        case 'end':
          if (f.reason === 'error' && f.error?.code === 'unauthorized') {
            this.stopped = true;
            this.ws = null;
            this.o.state?.('unauthorized', f.error.message);
          }
          break;
      }
    };
    ws.onclose = () => {
      if (this.ws !== ws || this.stopped) return;
      this.ws = null;
      if (this.staging) this.cursor = ''; // a cursor from an unfinished snapshot cannot resume it
      this.staging = null;
      if (!opened) {
        // The stream was refused before the upgrade: start over, which checks access through REST again.
        this.cursor = '';
        this.retry('The events stream was refused', true);
        return;
      }
      this.retry('Connection lost');
    };
  }

  private async poll(gen: number) {
    try {
      const data = await request<{ sessions: Session[] }>('GET', '/v1/sessions');
      if (this.stopped || gen !== this.gen) return;

      const before = new Set(this.sessions.keys());
      this.sessions.clear();
      for (const s of data.sessions) if (!this.o.session || s.id === this.o.session) this.sessions.set(s.id, s);
      for (const id of before) if (!this.sessions.has(id)) this.o.gone?.(id, 'removed');
      this.attempt = 0;
      this.o.state?.('live');
      this.o.changed();
      this.timer = setTimeout(() => void this.poll(gen), POLL_MS);
    } catch (err) {
      if (this.stopped || gen !== this.gen) return;
      if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
        this.stopped = true;
        this.o.state?.('unauthorized', err.message);
        return;
      }
      this.retry(err instanceof Error ? err.message : String(err), true);
    }
  }

  private retry(detail: string, restart = false) {
    clearTimeout(this.timer);
    this.attempt++;
    this.o.state?.(this.attempt > 2 ? 'error' : 'retrying', detail);
    const delay = Math.min(15_000, 500 * 2 ** Math.min(this.attempt, 5));
    this.timer = setTimeout(() => {
      if (this.stopped) return;
      if (restart || !this.discovery) void this.start();
      else this.connect();
    }, delay);
  }
}
