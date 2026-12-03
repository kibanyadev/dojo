// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import Terminal, { SCREEN_READER_KEY, SCROLLBACK } from './Terminal';
import { RETRY_MS } from '../lib/terminalLink';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const xterm = vi.hoisted(() => ({ instances: [] as unknown[] }));
interface FakeTerm {
  opts: Record<string, unknown>;
  options: Record<string, unknown>;
  cols: number;
  rows: number;
  written: Uint8Array[];
  resets: number;
  disposed: boolean;
  keyHandler: ((e: KeyboardEvent) => boolean) | null;
  data: ((d: string) => void) | null;
  resize: ((s: { cols: number; rows: number }) => void) | null;
}
vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    cols = 90;
    rows = 28;
    written: Uint8Array[] = [];
    resets = 0;
    disposed = false;
    keyHandler: FakeTerm['keyHandler'] = null;
    data: FakeTerm['data'] = null;
    resize: FakeTerm['resize'] = null;
    options: Record<string, unknown>;
    constructor(readonly opts: Record<string, unknown>) {
      this.options = { ...opts };
      xterm.instances.push(this);
    }
    loadAddon() {}
    open() {}
    write(b: Uint8Array) {
      this.written.push(b);
    }
    reset() {
      this.resets++;
    }
    dispose() {
      this.disposed = true;
    }
    attachCustomKeyEventHandler(fn: FakeTerm['keyHandler']) {
      this.keyHandler = fn;
    }
    onData(fn: FakeTerm['data']) {
      this.data = fn;
    }
    onBinary() {}
    onResize(fn: FakeTerm['resize']) {
      this.resize = fn;
    }
  },
}));
vi.mock('@xterm/addon-fit', () => ({ FitAddon: class { fit() {} } }));
vi.mock('@xterm/xterm/css/xterm.css', () => ({}));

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
}
const ws = () => FakeWS.all[FakeWS.all.length - 1]!;
const term = () => xterm.instances[xterm.instances.length - 1] as FakeTerm;

let container: HTMLDivElement;
let root: Root;
const onLeave = vi.fn();

beforeEach(() => {
  vi.useFakeTimers();
  FakeWS.all = [];
  xterm.instances = [];
  localStorage.clear();
  vi.stubGlobal('WebSocket', FakeWS);
  vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} });
  container = document.createElement('div');
  document.body.append(container);
  root = createRoot(container);
});
afterEach(() => {
  act(() => root.unmount());
  container.remove();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  onLeave.mockReset();
});

const mount = (onStatus?: () => void) => act(() => root.render(<Terminal label="root@lab hosted machine" onLeave={onLeave} onStatus={onStatus} />));
const open = () =>
  act(() => {
    ws().readyState = 1;
    ws().onopen?.();
  });

describe('Terminal', () => {
  it('is a named pane with the leave hint, 5,000 lines of scrollback and the font', () => {
    mount();
    expect(container.querySelector('section')?.getAttribute('aria-label')).toBe('root@lab hosted machine');
    expect(container.textContent).toContain('Press Ctrl+Shift+X to leave the terminal.');
    expect(term().opts.scrollback).toBe(SCROLLBACK);
    expect(String(term().opts.fontFamily)).toContain('JetBrains Mono');
    expect(ws().url).toContain('cols=90&rows=28');
  });

  it('relays keystrokes, resizes and output', () => {
    mount();
    open();
    act(() => term().data?.('ls\r'));
    act(() => term().resize?.({ cols: 100, rows: 40 }));
    act(() => ws().onmessage?.({ data: new Uint8Array([65]).buffer }));
    expect(ws().sent.map((f) => (typeof f === 'string' ? f : [...f]))).toEqual([[108, 115, 13], '{"type":"resize","cols":100,"rows":40}']);
    expect(term().written.map((b) => [...b])).toEqual([[65]]);
  });

  it('Ctrl+Shift+X leaves the terminal and is not sent to the shell', () => {
    mount();
    const key = (init: KeyboardEventInit) => term().keyHandler!(new KeyboardEvent('keydown', init));
    expect(key({ key: 'X', ctrlKey: true, shiftKey: true })).toBe(false);
    expect(onLeave).toHaveBeenCalledTimes(1);
    expect(key({ key: 'x', ctrlKey: true })).toBe(true);
    expect(onLeave).toHaveBeenCalledTimes(1);
  });

  it('screen reader mode starts from the stored choice, switches live and is remembered', () => {
    localStorage.setItem(SCREEN_READER_KEY, '1');
    mount();
    const box = container.querySelector<HTMLInputElement>('input[type=checkbox]')!;
    expect(box.checked).toBe(true);
    expect(term().opts.screenReaderMode).toBe(true);
    act(() => box.click());
    expect(term().options.screenReaderMode).toBe(false);
    expect(localStorage.getItem(SCREEN_READER_KEY)).toBe('0');
  });

  it('still works when storage throws', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('blocked');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('blocked');
    });
    mount();
    act(() => container.querySelector<HTMLInputElement>('input[type=checkbox]')!.click());
    expect(term().options.screenReaderMode).toBe(true);
    vi.restoreAllMocks();
  });

  it('retries once, then shows Reconnect in a polite status; Reconnect reopens and resets the screen', () => {
    const onStatus = vi.fn();
    mount(onStatus);
    open();
    act(() => ws().onclose?.({ code: 1006 }));
    expect(container.querySelector('[role=status]')?.textContent).toContain('Trying again');
    act(() => vi.advanceTimersByTime(RETRY_MS));
    expect(FakeWS.all).toHaveLength(2);
    act(() => ws().onclose?.({ code: 1006 }));
    const status = container.querySelector('[role=status]')!;
    expect(status.getAttribute('aria-live')).toBe('polite');
    expect(status.textContent).toContain('The connection to your machine dropped.');
    act(() => status.querySelector('button')!.click());
    expect(FakeWS.all).toHaveLength(3);
    open();
    expect(term().resets).toBe(1);
    expect(container.querySelector('[role=status] button')).toBeNull();
    expect(onStatus).toHaveBeenCalledWith({ kind: 'dropped' });
  });

  it('says why the machine ended and offers no Reconnect', () => {
    mount();
    open();
    act(() => {
      ws().onmessage?.({ data: '{"type":"closed","reason":"idle"}' });
      ws().onclose?.({ code: 4000 });
    });
    expect(container.querySelector('[role=status]')?.textContent).toBe('The machine stopped after 15 minutes without typing.');
    expect(container.querySelector('button')).toBeNull();
  });

  it('closes the socket and disposes xterm on unmount', () => {
    mount();
    open();
    act(() => root.unmount());
    expect(ws().readyState).toBe(3);
    expect(term().disposed).toBe(true);
    root = createRoot(container);
  });
});
