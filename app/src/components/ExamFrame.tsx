import type { ReactNode } from 'react';
import { Link } from 'react-router';
import { Logo } from './Logo';
import { useLiveData } from '../lib/stream';

type MarkState = 'ok' | 'failed' | 'warn' | 'waiting';

const WORD: Record<MarkState, string> = { ok: 'Passed', failed: 'Failed', warn: 'Warning', waiting: 'Not checked yet' };

/** A shape and a word as well as a color: check, cross, bang or an empty ring. */
export function ExamMark({ state }: { state: MarkState }) {
  const glyph = { ok: '✓', failed: '✕', warn: '!', waiting: '' }[state];
  const tone = { ok: 'bg-ok text-white', failed: 'bg-bad text-white', warn: 'bg-accentsoft text-accentink', waiting: 'box-border border-2 border-muted' }[state];
  return (
    <span className={`inline-flex size-5 flex-none items-center justify-center rounded-full text-xs font-extrabold ${tone}`}>
      <span aria-hidden="true">{glyph}</span>
      <span className="sr-only">{WORD[state]}</span>
    </span>
  );
}

/**
 * The on-call header of the exam pages (technical-design 3.13, Web): the role, the parts, what holds, the clock and a way out.
 * Before the clock starts every part reads "not started" and the clock shows the full time.
 */
export function ExamFrame({ role, parts, clock, note, leave = true, children }: { role: string; parts: string[]; clock: string; note: string; leave?: boolean; children: ReactNode }) {
  useLiveData();
  const clockPill = (
    <span className="inline-flex h-[34px] items-center gap-2 rounded-[10px] bg-surface2 px-3 font-mono text-[15px] font-bold">
      <span aria-hidden="true" className="size-2 rounded-full bg-ctl" />
      <span className="sr-only">Time on the clock: </span>
      {clock}
    </span>
  );
  return (
    <div className="min-h-screen bg-bg font-sans text-fg">
      <header className="border-b border-line bg-surface">
        <div className="mx-auto flex max-w-[1232px] items-center justify-between gap-4 px-3 py-2 md:px-6 md:py-2.5">
          <Link to="/today" aria-label="Stack Dojo, home" className="flex min-h-11 items-center gap-2.5 text-fg no-underline">
            <Logo size={28} stroke={2.66} />
            <span className="font-mono text-sm font-semibold md:text-[15px]">exam · {role}</span>
          </Link>
          <ol aria-label="The parts of your work day" className="m-0 hidden list-none overflow-hidden rounded-[10px] border border-line bg-surface p-0 md:inline-flex">
            {parts.map((p, i) => (
              <li key={p} className={`inline-flex h-[30px] items-center gap-1.5 px-2.5 text-[13px] font-semibold text-muted ${i > 0 ? 'border-l border-line' : ''}`}>
                <span aria-hidden="true" className="size-3.5 flex-none rounded-full border-2 border-ctl" />
                {p}
                <span className="sr-only">, not started</span>
              </li>
            ))}
          </ol>
          <div className="flex items-center gap-3">
            <span className="hidden text-right font-mono text-xs leading-[1.35] whitespace-pre-line text-muted md:block">{note}</span>
            {clockPill}
            {leave && (
              <Link to="/today" className="hidden text-[13px] font-bold text-fg2 md:inline">
                Leave
              </Link>
            )}
          </div>
        </div>
        <div className="flex items-center gap-2.5 px-3 pb-2.5 md:hidden">
          <div role="img" aria-label={`${parts.length} parts, not started`} className="flex flex-1 gap-1">
            {parts.map((p) => (
              <span key={p} title={`${p}: not started`} className="h-1.5 flex-1 rounded-[3px] bg-ctl opacity-35" />
            ))}
          </div>
          <span className="font-mono text-[11px] whitespace-nowrap text-muted">{parts.length} parts · not started</span>
        </div>
      </header>
      <main className="mx-auto flex max-w-[1200px] flex-col gap-6 px-4 pt-[18px] pb-24 md:px-6 md:pt-9 md:pb-12">{children}</main>
    </div>
  );
}
