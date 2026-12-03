import { Suspense, useEffect, useRef, useState, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Markdown } from '../lib/markdown';
import { clockTime, hoursLine, labWarnings, stopsAt, type HostedLab } from '../lib/lab';
import { fetchMe, ME_KEY } from '../lib/me';
import { useMobile } from '../lib/phone';
import { useTicket } from '../lib/read';
import { LazyTerminal } from './LazyTerminal';

const card = 'flex flex-col gap-4 rounded-2xl border border-line bg-surface p-5';

/** A clock that ticks every 15 s while the lab is up, so the warnings appear on time between refetches. */
function useNow(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 15_000);
    return () => clearInterval(id);
  }, []);
  return now;
}

/**
 * H1 while a hosted lab is ready or running (technical-design 3.12, Web): the ticket on the left, the terminal on the right.
 * Under 768 px no terminal mounts, so no socket opens. `stop` is the Stop button, which Ctrl+Shift+X in the terminal focuses.
 * `onEnded` runs when the terminal learns the machine ended, so the page reads the lab at once.
 */
export function HostedMachine({ lab, stop, onEnded }: { lab: HostedLab; stop: ReactNode; onEnded: () => void }) {
  const stopRow = useRef<HTMLDivElement>(null);
  const phone = useMobile();
  const now = useNow();
  const ticket = useTicket(lab.item_id).data;
  // The quota is read fresh on every /v1/me call; one minute keeps the hours line honest while the lab runs.
  const quota = useQuery({ queryKey: ME_KEY, queryFn: fetchMe, retry: false, refetchInterval: 60_000 }).data?.quota;
  const warnings = labWarnings(lab, now);
  const at = stopsAt(lab);
  const controls = (
    <div ref={stopRow} className="flex flex-wrap items-center gap-3">
      {at && <span className="font-mono text-sm text-fg">Stops at {clockTime(at)}</span>}
      {stop}
    </div>
  );
  const warn = (
    <div role="status" aria-live="polite" className="flex flex-col gap-1 empty:hidden">
      {warnings.map((w) => (
        <p key={w} className="m-0 text-sm font-semibold text-bad">
          {w}
        </p>
      ))}
    </div>
  );

  if (phone) {
    return (
      <section aria-labelledby="lab-ready" className={card}>
        <h2 id="lab-ready" className="m-0 text-[17px] font-extrabold">
          Your machine is ready.
        </h2>
        <p className="m-0 text-[15px] leading-[1.55] text-fg2">The terminal needs a computer: open this page on one.</p>
        <p className="m-0 text-[15px] text-fg2">{lab.item_title}</p>
        {warn}
        {controls}
      </section>
    );
  }
  return (
    <div className="grid items-start gap-5 md:grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)] md:gap-6">
      <section aria-labelledby="lab-ticket" className={card}>
        <h2 id="lab-ticket" className="m-0 text-[17px] font-extrabold">
          {lab.item_title}
        </h2>
        {ticket?.brief && <Markdown source={ticket.brief} />}
      </section>
      <section aria-labelledby="lab-ready" className={card}>
        <h2 id="lab-ready" className="m-0 text-[17px] font-extrabold">
          Your machine is ready.
        </h2>
        {warn}
        <Suspense
          fallback={
            <p role="status" className="m-0 text-muted">
              Loading the terminal...
            </p>
          }
        >
          <LazyTerminal label="Hosted machine, no internet" onLeave={() => stopRow.current?.querySelector('button')?.focus()} onStatus={(s) => s.kind === 'ended' && onEnded()} />
        </Suspense>
        {controls}
        {quota && <p className={`m-0 text-sm ${quota.state === 'ok' ? 'text-muted' : 'font-semibold text-fg'}`}>{hoursLine(quota)}</p>}
      </section>
    </div>
  );
}
