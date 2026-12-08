// An attach stream (docs/api.md section 7.4) that reconnects on its own. After a dropped connection it resumes from
// the output offset it has applied, so the server sends only the missing output, or a fresh reset when it no longer
// holds that output.

import { APIError, decode, inputFrame, openStream, request, sessionPath, type ID, type ServerFrame } from './api';

type Frame<T extends ServerFrame['type']> = Extract<ServerFrame, { type: T }>;

export interface AttachOptions {
  role: 'viewer' | 'preview';
  label?: string;
  /** Scrollback rows in the redraw of the first reset. */
  history?: number;
  /** Keep the stream open when the program ends, so a program started again in the session shows up. */
  respawn?: boolean;
}

export interface AttachHandlers {
  /** The stream opened. After a reconnect the earlier output continues, unless a reset follows. */
  ready?(frame: Frame<'ready'>): void;
  /** Discard the terminal and size it; redraw data follows. */
  reset(frame: Frame<'reset'>): void;
  /** Terminal bytes, from a redraw or from live output; write them in order. */
  data(bytes: Uint8Array): void;
  resize?(cols: number, rows: number): void;
  writer?(frame: Frame<'writer'>): void;
  mode?(frame: Frame<'mode'>): void;
  error?(frame: Frame<'error'>): void;
  exit?(frame: Frame<'exit'>): void;
  /** With the respawn option: the program started again; the terminal keeps its contents. */
  respawn?(frame: Frame<'respawn'>): void;
  /** The stream ended for good: the session ended or was removed, access was refused, or stop was called. */
  end?(reason: string, error?: APIError): void;
  /** The connection dropped and the stream is trying again. */
  retrying?(attempt: number): void;
}

/** End reasons after which reconnecting cannot help. */
const FINAL = new Set(['closed', 'exited', 'removed', 'detached', 'revoked']);

export class AttachStream {
  private ws: WebSocket | null = null;
  private offset: number | null = null;
  private attempt = 0;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private stopped = false;
  private opened = false;
  private nextID = 1;
  /** Counts connections, so a probe or timer of an earlier one does nothing. */
  private gen = 0;

  constructor(
    private readonly session: ID,
    private readonly opts: AttachOptions,
    private readonly h: AttachHandlers,
  ) {}

  get connected(): boolean {
    return this.opened && this.ws?.readyState === WebSocket.OPEN;
  }

  start() {
    this.stopped = false;
    this.connect();
  }

  /** Closes the stream; no end handler runs. */
  stop() {
    this.stopped = true;
    this.gen++;
    clearTimeout(this.timer);
    const ws = this.ws;
    this.ws = null;
    if (ws && ws.readyState === WebSocket.OPEN) {
      try {
        ws.send(JSON.stringify({ type: 'close' }));
      } catch {
        // The socket is going away anyway.
      }
    }
    ws?.close(1000);
  }

  /** Reconnects at once with a fresh reset, for a manual retry after the stream ended. */
  restart() {
    this.stop();
    this.attempt = 0;
    this.offset = null;
    this.start();
  }

  /** Sends a client frame and returns its id, which the server's answer (writer or error) carries. */
  send(frame: Record<string, unknown>): number {
    const id = this.nextID++;
    this.raw(JSON.stringify({ ...frame, id }));
    return id;
  }

  /** Sends a client frame that takes no id (resize, redraw). */
  sendPlain(frame: Record<string, unknown>) {
    this.raw(JSON.stringify(frame));
  }

  sendInput(bytes: Uint8Array) {
    if (bytes.length) this.raw(inputFrame(bytes));
  }

  private raw(data: string | Uint8Array<ArrayBuffer>) {
    if (this.connected) this.ws!.send(data);
  }

  private connect() {
    clearTimeout(this.timer);
    this.opened = false;
    const gen = ++this.gen;
    const ws = openStream(`${sessionPath(this.session)}/attach`, {
      role: this.opts.role,
      label: this.opts.label,
      history: this.opts.history,
      respawn: this.opts.respawn,
      from: this.offset ?? undefined,
    });
    this.ws = ws;
    let ended = false;
    ws.onmessage = (event) => {
      if (this.ws !== ws) return;
      const msg = decode(event.data);
      if (!msg) return;
      if (msg.kind === 'output') {
        // The server marks each output frame with the raw output offset it ends at, which counts bytes the stream
        // filtered out; counting the received bytes instead would drift once anything was filtered.
        if (msg.offset !== undefined) this.offset = msg.offset;
        else if (this.offset !== null) this.offset += msg.data.length;
        this.h.data(msg.data);
        return;
      }
      if (msg.kind === 'redraw') {
        this.h.data(msg.data);
        return;
      }
      if (msg.kind !== 'frame') return;
      const f = msg.frame;
      switch (f.type) {
        case 'ready':
          this.opened = true;
          this.attempt = 0;
          this.h.ready?.(f);
          break;
        case 'reset':
          this.offset = f.offset;
          this.h.reset(f);
          break;
        case 'resize':
          this.h.resize?.(f.cols, f.rows);
          break;
        case 'writer':
          this.h.writer?.(f);
          break;
        case 'mode':
          this.h.mode?.(f);
          break;
        case 'error':
          this.h.error?.(f);
          break;
        case 'exit':
          this.h.exit?.(f);
          break;
        case 'respawn':
          this.offset = f.offset;
          this.h.respawn?.(f);
          break;
        case 'end':
          ended = true;
          if (FINAL.has(f.reason) || f.reason === 'error') {
            this.stopped = true;
            this.ws = null;
            this.h.end?.(f.reason, f.error ? new APIError(0, f.error) : undefined);
          }
          break;
      }
    };
    ws.onclose = () => {
      if (this.ws !== ws || this.stopped) return;
      this.ws = null;
      const wasOpen = this.opened;
      this.opened = false;
      if (!wasOpen && !ended) {
        // A stream refused before the upgrade gives the browser no status; ask the REST API why.
        void this.probe(gen);
        return;
      }
      this.retry(gen);
    };
  }

  private async probe(gen: number) {
    try {
      await request('GET', sessionPath(this.session));
    } catch (err) {
      if (this.stopped || gen !== this.gen) return;
      if (err instanceof APIError && (err.status === 401 || err.status === 403 || err.status === 404)) {
        this.stopped = true;
        this.h.end?.(err.status === 404 ? 'removed' : 'error', err);
        return;
      }
    }
    if (!this.stopped && gen === this.gen) this.retry(gen);
  }

  private retry(gen: number) {
    clearTimeout(this.timer);
    this.attempt++;
    this.h.retrying?.(this.attempt);
    const delay = Math.min(15_000, 500 * 2 ** Math.min(this.attempt, 5));
    this.timer = setTimeout(() => {
      if (!this.stopped && gen === this.gen) this.connect();
    }, delay);
  }
}
