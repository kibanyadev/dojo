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

export type PartState = 'done' | 'current' | 'todo';
const PART_WORD: Record<PartState, string> = { done: 'done', current: 'in progress', todo: 'not started' };

function PartDot({ state, size }: { state: PartState; size: 'sm' | 'xs' }) {
  const box = size === 'sm' ? 'size-[18px] text-[11px]' : 'size-3.5 text-[9px]';
  const tone = { done: 'bg-ok text-white', current: 'bg-accent text-white', todo: 'box-border border-2 border-ctl' }[state];
  return (
    <span className={`inline-flex ${box} flex-none items-center justify-center rounded-full ${tone}`}>
      <span aria-hidden="true">{state === 'done' ? '✓' : ''}</span>
      <span className="sr-only">{PART_WORD[state]}</span>
    </span>
  );
}

/**
 * The on-call header of the exam pages (technical-design 3.13, Web): the role, the parts, what holds, the clock and a way out.
 * Before the clock starts every part reads "not started" and the clock shows the full time.
 */
export function ExamFrame({
  role,
  parts,
  states,
  clock,
  clockSlot,
  actions,
  note,
  leave = true,
  onLeave,
  children,
}: {
  role: string;
  parts: string[];
  /** Per part; without it every part reads "not started". */
  states?: PartState[];
  clock: string;
  /** Replaces the plain clock pill (running, paused and hidden clocks). */
  clockSlot?: ReactNode;
  /** Buttons before the clock: extra time, Pause, Resume. */
  actions?: ReactNode;
  note: string;
  leave?: boolean;
  /** Leave becomes a button that asks first. */
  onLeave?: () => void;
  children: ReactNode;
}) {
  useLiveData();
  const clockPill = clockSlot ?? (
    <span className="inline-flex h-[34px] items-center gap-2 rounded-[10px] bg-surface2 px-3 font-mono text-[15px] font-bold">
      <span aria-hidden="true" className="size-2 rounded-full bg-ctl" />
      <span className="sr-only">Time on the clock: </span>
      {clock}
    </span>
  );
  return (
    <div className="min-h-screen bg-bg font-sans text-fg">
      <header className="sticky top-0 z-[60] border-b border-line bg-surface">
        <div className="mx-auto flex max-w-[1232px] items-center justify-between gap-4 px-3 py-2 md:px-6 md:py-2.5">
          <Link to="/today" aria-label="Stack Dojo, home" className="flex min-h-11 items-center gap-2.5 text-fg no-underline">
            <Logo size={28} stroke={2.66} />
            <span className="font-mono text-sm font-semibold md:text-[15px]">exam · {role}</span>
          </Link>
          <ol aria-label="The parts of your work day" className="m-0 hidden list-none overflow-hidden rounded-[10px] border border-line bg-surface p-0 md:inline-flex">
            {parts.map((p, i) => (
              <li key={p} aria-current={states?.[i] === 'current' ? 'step' : undefined} className={`inline-flex h-[30px] max-w-[11rem] items-center gap-1.5 px-2.5 text-[13px] whitespace-nowrap ${states?.[i] === 'current' ? 'bg-accentsoft font-bold text-fg' : states?.[i] === 'done' ? 'font-semibold text-fg' : 'font-semibold text-muted'} ${i > 0 ? 'border-l border-line' : ''}`}>
                <PartDot state={states?.[i] ?? 'todo'} size="xs" />
                <span className="truncate">{p}</span>
              </li>
            ))}
          </ol>
          <div className="flex items-center gap-3">
            <span className="hidden text-right font-mono text-xs leading-[1.35] whitespace-pre-line text-muted md:block">{note}</span>
            {actions}
            {clockPill}
            {leave && onLeave && (
              <button type="button" onClick={onLeave} className="hidden min-h-11 bg-transparent px-1 text-[13px] font-bold text-fg2 underline md:inline">
                Leave
              </button>
            )}
            {leave && !onLeave && (
              <Link to="/today" className="hidden text-[13px] font-bold text-fg2 md:inline">
                Leave
              </Link>
            )}
          </div>
        </div>
        <div className="flex items-center gap-2.5 px-3 pb-2.5 md:hidden">
          <div role="img" aria-label={states ? `${states.filter((x) => x === 'done').length} of ${parts.length} parts done` : `${parts.length} parts, not started`} className="flex flex-1 gap-1">
            {parts.map((p, i) => (
              <span key={p} title={`${p}: ${PART_WORD[states?.[i] ?? 'todo']}`} className={`h-1.5 flex-1 rounded-[3px] ${states?.[i] === 'done' ? 'bg-ok' : states?.[i] === 'current' ? 'bg-accent' : 'bg-ctl opacity-35'}`} />
            ))}
          </div>
          <span className="font-mono text-[11px] whitespace-nowrap text-muted">{states ? `${states.filter((x) => x === 'done').length} of ${parts.length} done` : `${parts.length} parts · not started`}</span>
        </div>
      </header>
      <main className="mx-auto flex max-w-[1200px] flex-col gap-6 px-4 pt-[18px] pb-24 md:px-6 md:pt-9 md:pb-12">{children}</main>
    </div>
  );
}
