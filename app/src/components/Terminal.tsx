import { useEffect, useRef, useState } from 'react';
import { Terminal as XTerm } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import '@xterm/xterm/css/xterm.css';
import { binaryStringBytes, openLink, type LinkStatus, type TerminalLink } from '../lib/terminalLink';
import { readStored, writeStored } from '../lib/storage';

export const SCREEN_READER_KEY = 'dojo.terminal.screenReader';
export const SCROLLBACK = 5000;

export interface TerminalProps {
  /** The pane's accessible name, e.g. "root@exam-7f3a hosted machine". */
  label: string;
  /** Ctrl+Shift+X: the page moves focus to Stop (Tab belongs to the shell). */
  onLeave: () => void;
  onStatus?: (status: LinkStatus) => void;
  /** The WebSocket route; the lab's by default. */
  path?: string;
}

const ENDED_TEXT: Record<string, string> = {
  exited: 'The shell ended.',
  idle: 'The machine stopped after 15 minutes without typing.',
  quota: 'The machine stopped: your hosted hours ran out.',
  paused: 'The exam is paused.',
  submitted: 'The exam was submitted.',
};

// The L3 terminal tokens (styles.css); undefined falls back to xterm's own colors.
function token(name: string): string | undefined {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || undefined;
}

export function statusText(s: LinkStatus): string {
  switch (s.kind) {
    case 'connecting':
      return 'Connecting to your machine.';
    case 'open':
      return '';
    case 'retrying':
      return 'The connection to your machine dropped. Trying again.';
    case 'dropped':
      return 'The connection to your machine dropped.';
    case 'ended':
      return ENDED_TEXT[s.reason] ?? 'The machine ended.';
  }
}

/** The lazy chunk (R41): load it with `import('./Terminal')` on /lab only. */
export default function Terminal({ label, onLeave, onStatus, path }: TerminalProps) {
  const host = useRef<HTMLDivElement>(null);
  const term = useRef<XTerm | null>(null);
  const link = useRef<TerminalLink | null>(null);
  const leave = useRef(onLeave);
  const report = useRef(onStatus);
  const [status, setStatus] = useState<LinkStatus>({ kind: 'connecting' });
  const [screenReader, setScreenReader] = useState(() => readStored(SCREEN_READER_KEY) === '1');
  const srInitial = useRef(screenReader);

  useEffect(() => {
    leave.current = onLeave;
    report.current = onStatus;
  });

  useEffect(() => {
    const el = host.current;
    if (!el) return;
    const t = new XTerm({
      fontFamily: "'JetBrains Mono Variable', monospace",
      scrollback: SCROLLBACK,
      screenReaderMode: srInitial.current,
      cursorBlink: true,
      theme: { background: token('--color-term'), foreground: token('--color-termfg') },
    });
    const fit = new FitAddon();
    t.loadAddon(fit);
    t.open(el);
    fit.fit();
    t.attachCustomKeyEventHandler((e) => {
      if (e.type === 'keydown' && e.ctrlKey && e.shiftKey && e.key.toLowerCase() === 'x') {
        leave.current();
        return false;
      }
      return true;
    });
    const l = openLink(() => ({ cols: t.cols, rows: t.rows }), {
      onOutput: (b) => t.write(b),
      onReset: () => t.reset(),
      onStatus: (s) => {
        setStatus(s);
        report.current?.(s);
      },
    }, path);
    t.onData((d) => l.sendInput(d));
    t.onBinary((d) => l.sendInput(binaryStringBytes(d)));
    t.onResize(({ cols, rows }) => l.resize({ cols, rows }));
    const ro = new ResizeObserver(() => fit.fit());
    ro.observe(el);
    term.current = t;
    link.current = l;
    return () => {
      ro.disconnect();
      l.dispose();
      t.dispose();
      term.current = null;
      link.current = null;
    };
  }, [path]);

  function toggleScreenReader(on: boolean) {
    setScreenReader(on);
    writeStored(SCREEN_READER_KEY, on ? '1' : '0');
    if (term.current) term.current.options.screenReaderMode = on;
  }

  const text = statusText(status);
  return (
    <section aria-label={label} className="flex flex-col gap-2">
      <p className="m-0 text-sm text-muted">Press Ctrl+Shift+X to leave the terminal.</p>
      <label className="flex items-center gap-2 text-sm">
        <input type="checkbox" checked={screenReader} onChange={(e) => toggleScreenReader(e.target.checked)} />
        Screen reader mode
      </label>
      <div ref={host} className="h-[420px] overflow-hidden rounded-xl bg-term p-2" />
      <div role="status" aria-live="polite" className="flex items-center gap-3 text-sm">
        {text && <span>{text}</span>}
        {status.kind === 'dropped' && (
          <button type="button" onClick={() => link.current?.reconnect()} className="h-10 rounded-[10px] border border-ctl bg-surface px-4 text-[15px] font-bold text-fg">
            Reconnect
          </button>
        )}
      </div>
    </section>
  );
}
