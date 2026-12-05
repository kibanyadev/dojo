/** The terminal WebSocket client (technical-design 3.12, "Terminal frames"). No xterm in here. */

export const TERMINAL_PATH = '/v1/labs/current/terminal';
export const EXAM_TERMINAL_PATH = '/v1/exams/current/terminal';
export const MAX_INPUT_FRAME = 16 * 1024;
export const RETRY_MS = 2000;
export const STABLE_MS = 10_000;
export const COLS_RANGE = [10, 500] as const;
export const ROWS_RANGE = [5, 200] as const;

export type LinkStatus =
  | { kind: 'connecting' }
  | { kind: 'open' }
  /** One automatic retry is waiting. */
  | { kind: 'retrying' }
  /** The socket is gone and the machine may still be up: offer Reconnect. */
  | { kind: 'dropped' }
  /** The machine or the shell ended; `reason` is the server's (`idle`, `quota`, `exited`...). */
  | { kind: 'ended'; reason: string };

export interface LinkHandlers {
  onOutput: (bytes: Uint8Array) => void;
  onStatus: (status: LinkStatus) => void;
  /** A fresh shell after a reconnect: the old screen no longer matches it. */
  onReset?: () => void;
}

export interface Size {
  cols: number;
  rows: number;
}

export interface TerminalLink {
  sendInput: (data: string | Uint8Array<ArrayBuffer>) => void;
  resize: (size: Size) => void;
  reconnect: () => void;
  dispose: () => void;
}

const clamp = (n: number, [lo, hi]: readonly [number, number]) => (Number.isNaN(n) ? lo : Math.min(hi, Math.max(lo, Math.round(n))));

export function clampSize({ cols, rows }: Size): Size {
  return { cols: clamp(cols, COLS_RANGE), rows: clamp(rows, ROWS_RANGE) };
}

/** The page's own origin, `ws` or `wss` (R23, R40: the Origin check is the CSRF check). */
export function terminalURL(loc: Pick<Location, 'protocol' | 'host'>, size: Size, path = TERMINAL_PATH): string {
  const { cols, rows } = clampSize(size);
  return `${loc.protocol === 'https:' ? 'wss' : 'ws'}://${loc.host}${path}?cols=${cols}&rows=${rows}`;
}

/** Input bytes in frames of at most 16 KiB; a frame boundary may fall inside a character, which the pty does not mind. */
export function inputFrames(data: string | Uint8Array<ArrayBuffer>): Uint8Array<ArrayBuffer>[] {
  const bytes = typeof data === 'string' ? new TextEncoder().encode(data) : data;
  const frames: Uint8Array<ArrayBuffer>[] = [];
  for (let i = 0; i < bytes.length; i += MAX_INPUT_FRAME) frames.push(bytes.subarray(i, i + MAX_INPUT_FRAME));
  return frames;
}

/** xterm's `onBinary` hands bytes as a latin-1 string. */
export function binaryStringBytes(s: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(s, (c) => c.charCodeAt(0) & 0xff);
}

/** The reason of the server's `{"type":"closed","reason":...}` text frame, or null for any other text. */
export function closedReason(text: string): string | null {
  try {
    const v: unknown = JSON.parse(text);
    if (typeof v === 'object' && v !== null && (v as { type?: unknown }).type === 'closed') {
      const reason = (v as { reason?: unknown }).reason;
      return typeof reason === 'string' && reason !== '' ? reason : 'ended';
    }
  } catch {
    // Not JSON: ignore it.
  }
  return null;
}

export function openLink(getSize: () => Size, handlers: LinkHandlers, path = TERMINAL_PATH): TerminalLink {
  let ws: WebSocket | null = null;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let stableTimer: ReturnType<typeof setTimeout> | undefined;
  let retried = false;
  let everOpened = false;
  let disposed = false;
  let ended = false;

  const status = (s: LinkStatus) => {
    if (!disposed) handlers.onStatus(s);
  };

  function connect() {
    let reason: string | null = null;
    let opened = false;
    const socket = new WebSocket(terminalURL(location, getSize(), path));
    ws = socket;
    socket.binaryType = 'arraybuffer';
    status({ kind: 'connecting' });
    socket.onopen = () => {
      if (disposed || ws !== socket) return;
      if (everOpened) handlers.onReset?.();
      everOpened = true;
      opened = true;
      // The retry allowance comes back only once a connection held; accept-then-close must not loop.
      stableTimer = setTimeout(() => (retried = false), STABLE_MS);
      status({ kind: 'open' });
    };
    socket.onmessage = (e: MessageEvent<unknown>) => {
      if (disposed || ws !== socket) return;
      if (typeof e.data === 'string') {
        reason = closedReason(e.data) ?? reason;
        return;
      }
      if (e.data instanceof ArrayBuffer) handlers.onOutput(new Uint8Array(e.data));
    };
    socket.onclose = (e: CloseEvent) => {
      if (disposed || ws !== socket) return;
      ws = null;
      clearTimeout(stableTimer);
      // `runner` and 4002 mean our stream broke, not the machine: the lab may be fine.
      const runnerBroke = reason === 'runner' || e.code === 4002;
      if (!runnerBroke && (e.code === 1000 || e.code === 4000 || reason !== null)) {
        ended = true;
        status({ kind: 'ended', reason: reason ?? (e.code === 1000 ? 'exited' : 'ended') });
        return;
      }
      // 4001 is a bug on our side and a handshake that never opened is a refusal: a retry repeats either.
      if (opened && e.code !== 4001 && !retried) {
        retried = true;
        status({ kind: 'retrying' });
        retryTimer = setTimeout(connect, RETRY_MS);
        return;
      }
      status({ kind: 'dropped' });
    };
  }

  connect();

  return {
    sendInput(data) {
      if (ws?.readyState !== WebSocket.OPEN) return;
      for (const f of inputFrames(data)) ws.send(f);
    },
    resize(size) {
      if (ws?.readyState !== WebSocket.OPEN) return;
      ws.send(JSON.stringify({ type: 'resize', ...clampSize(size) }));
    },
    reconnect() {
      if (disposed || ended || ws) return;
      clearTimeout(retryTimer);
      retried = false;
      connect();
    },
    dispose() {
      disposed = true;
      clearTimeout(retryTimer);
      clearTimeout(stableTimer);
      ws?.close();
      ws = null;
    },
  };
}
