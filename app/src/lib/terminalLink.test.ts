// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { binaryStringBytes, clampSize, closedReason, EXAM_TERMINAL_PATH, inputFrames, MAX_INPUT_FRAME, openLink, RETRY_MS, STABLE_MS, terminalURL, type LinkStatus } from './terminalLink';

class FakeWS {
  static all: FakeWS[] = [];
  static OPEN = 1;
  readyState = 0;
  binaryType = '';
  sent: (string | Uint8Array)[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((e: { data: unknown }) => void) | null = null;
  onclose: ((e: { code: number }) => void) | null = null;
  constructor(readonly url: string) {
    FakeWS.all.push(this);
  }
  send(d: string | Uint8Array) {
    this.sent.push(d);
  }
  close() {
    this.readyState = 3;
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  text(s: string) {
    this.onmessage?.({ data: s });
  }
  bytes(b: number[]) {
    this.onmessage?.({ data: new Uint8Array(b).buffer });
  }
  drop(code: number) {
    this.readyState = 3;
    this.onclose?.({ code });
  }
}

function setup() {
  const statuses: LinkStatus[] = [];
  const out: number[][] = [];
  const reset = vi.fn();
  const link = openLink(() => ({ cols: 100, rows: 30 }), {
    onOutput: (b) => out.push([...b]),
    onStatus: (s) => statuses.push(s),
    onReset: reset,
  });
  return { link, statuses, out, reset, ws: () => FakeWS.all[FakeWS.all.length - 1]! };
}
const kinds = (s: LinkStatus[]) => s.map((x) => x.kind);

beforeEach(() => {
  vi.useFakeTimers();
  FakeWS.all = [];
  vi.stubGlobal('WebSocket', FakeWS);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('helpers', () => {
  it('clamps to the runner bounds', () => {
    expect(clampSize({ cols: 3, rows: 900 })).toEqual({ cols: 10, rows: 200 });
    expect(clampSize({ cols: 600, rows: 1 })).toEqual({ cols: 500, rows: 5 });
    expect(clampSize({ cols: NaN, rows: NaN })).toEqual({ cols: 10, rows: 5 });
  });
  it('builds the same-origin URL with ws or wss', () => {
    expect(terminalURL({ protocol: 'https:', host: 'dojo.example' }, { cols: 80, rows: 24 })).toBe('wss://dojo.example/v1/labs/current/terminal?cols=80&rows=24');
    expect(terminalURL({ protocol: 'https:', host: 'dojo.example' }, { cols: 80, rows: 24 }, EXAM_TERMINAL_PATH)).toBe('wss://dojo.example/v1/exams/current/terminal?cols=80&rows=24');
    expect(terminalURL({ protocol: 'http:', host: 'localhost:4321' }, { cols: 80, rows: 24 })).toMatch(/^ws:\/\/localhost:4321\//);
  });
  it('splits input in frames of at most 16 KiB', () => {
    const frames = inputFrames('a'.repeat(MAX_INPUT_FRAME * 2 + 1));
    expect(frames.map((f) => f.length)).toEqual([MAX_INPUT_FRAME, MAX_INPUT_FRAME, 1]);
    expect([...inputFrames('é')[0]!]).toEqual([0xc3, 0xa9]);
  });
  it('turns a latin-1 binary string into bytes', () => {
    expect([...binaryStringBytes('\x1b[M\xff')]).toEqual([0x1b, 0x5b, 0x4d, 0xff]);
  });
  it('reads only the closed text frame', () => {
    expect(closedReason('{"type":"closed","reason":"idle"}')).toBe('idle');
    expect(closedReason('{"type":"closed"}')).toBe('ended');
    expect(closedReason('{"type":"other"}')).toBeNull();
    expect(closedReason('nope')).toBeNull();
  });
});

describe('openLink', () => {
  it('connects to the path it is given', () => {
    const l = openLink(() => ({ cols: 80, rows: 24 }), { onOutput: () => {}, onStatus: () => {} }, EXAM_TERMINAL_PATH);
    expect(FakeWS.all.at(-1)!.url).toContain('/v1/exams/current/terminal?cols=80&rows=24');
    l.dispose();
  });
  it('connects with the size, sends binary input and a JSON resize', () => {
    const { link, ws, statuses } = setup();
    expect(ws().url).toContain('/v1/labs/current/terminal?cols=100&rows=30');
    expect(ws().binaryType).toBe('arraybuffer');
    link.sendInput('ls');
    expect(ws().sent).toEqual([]);
    ws().open();
    link.sendInput('ls');
    link.resize({ cols: 120, rows: 40 });
    expect(ws().sent.map((f) => (typeof f === 'string' ? f : [...f]))).toEqual([[0x6c, 0x73], '{"type":"resize","cols":120,"rows":40}']);
    expect(kinds(statuses)).toEqual(['connecting', 'open']);
  });

  it('delivers binary output and ignores unknown text', () => {
    const { ws, out } = setup();
    ws().open();
    ws().bytes([104, 105]);
    ws().text('{"type":"x"}');
    expect(out).toEqual([[104, 105]]);
  });

  it('ends with the reason of the closed frame, never retrying', () => {
    const { ws, statuses } = setup();
    ws().open();
    ws().text('{"type":"closed","reason":"quota"}');
    ws().drop(4000);
    expect(statuses.at(-1)).toEqual({ kind: 'ended', reason: 'quota' });
    vi.advanceTimersByTime(RETRY_MS * 2);
    expect(FakeWS.all).toHaveLength(1);
  });

  it('ends as exited on 1000 and as ended on a bare 4000', () => {
    const a = setup();
    a.ws().open();
    a.ws().drop(1000);
    expect(a.statuses.at(-1)).toEqual({ kind: 'ended', reason: 'exited' });
    const b = setup();
    b.ws().open();
    b.ws().drop(4000);
    expect(b.statuses.at(-1)).toEqual({ kind: 'ended', reason: 'ended' });
  });

  it('retries once after 2 s, resets the screen, then offers Reconnect', () => {
    const { ws, statuses, reset, link } = setup();
    ws().open();
    ws().drop(4002);
    expect(statuses.at(-1)).toEqual({ kind: 'retrying' });
    vi.advanceTimersByTime(RETRY_MS - 1);
    expect(FakeWS.all).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeWS.all).toHaveLength(2);
    ws().drop(1006);
    expect(statuses.at(-1)).toEqual({ kind: 'dropped' });
    vi.advanceTimersByTime(RETRY_MS * 3);
    expect(FakeWS.all).toHaveLength(2);
    link.reconnect();
    expect(FakeWS.all).toHaveLength(3);
    ws().open();
    expect(reset).toHaveBeenCalledTimes(1);
    expect(statuses.at(-1)).toEqual({ kind: 'open' });
  });

  it('gives the retry allowance back only after a connection held for 10 s', () => {
    const { ws, statuses } = setup();
    ws().open();
    ws().drop(1006);
    vi.advanceTimersByTime(RETRY_MS);
    ws().open();
    vi.advanceTimersByTime(STABLE_MS);
    ws().drop(1006);
    expect(statuses.at(-1)).toEqual({ kind: 'retrying' });
  });

  it('does not loop on a server that accepts then closes', () => {
    const { ws, statuses } = setup();
    ws().open();
    ws().drop(1006);
    vi.advanceTimersByTime(RETRY_MS);
    ws().open();
    vi.advanceTimersByTime(STABLE_MS - 1);
    ws().drop(1006);
    expect(statuses.at(-1)).toEqual({ kind: 'dropped' });
    vi.advanceTimersByTime(RETRY_MS * 3);
    expect(FakeWS.all).toHaveLength(2);
  });

  it('goes straight to Reconnect when the handshake never opened', () => {
    const { ws, statuses, link } = setup();
    ws().drop(1006);
    expect(kinds(statuses)).toEqual(['connecting', 'dropped']);
    vi.advanceTimersByTime(RETRY_MS * 2);
    expect(FakeWS.all).toHaveLength(1);
    link.reconnect();
    expect(FakeWS.all).toHaveLength(2);
  });

  it('treats a runner break (reason runner, 4002) as a drop: retry, then Reconnect', () => {
    const { ws, statuses, link } = setup();
    ws().open();
    ws().text('{"type":"closed","reason":"runner"}');
    ws().drop(4002);
    expect(statuses.at(-1)).toEqual({ kind: 'retrying' });
    vi.advanceTimersByTime(RETRY_MS);
    ws().open();
    ws().text('{"type":"closed","reason":"runner"}');
    ws().drop(4002);
    expect(statuses.at(-1)).toEqual({ kind: 'dropped' });
    link.reconnect();
    expect(FakeWS.all).toHaveLength(3);
  });

  it('does not retry a protocol error', () => {
    const { ws, statuses } = setup();
    ws().open();
    ws().drop(4001);
    expect(statuses.at(-1)).toEqual({ kind: 'dropped' });
  });

  it('does not reconnect an ended link or after dispose', () => {
    const a = setup();
    a.ws().open();
    a.ws().drop(1000);
    a.link.reconnect();
    expect(FakeWS.all).toHaveLength(1);
    const b = setup();
    b.ws().open();
    b.link.dispose();
    b.ws().drop(1006);
    vi.advanceTimersByTime(RETRY_MS * 2);
    expect(FakeWS.all).toHaveLength(2);
    expect(kinds(b.statuses)).toEqual(['connecting', 'open']);
  });
});
