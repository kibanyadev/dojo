import { useEffect, useId, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { enablePush } from '../lib/push';
import { SUBSCRIPTIONS_KEY } from '../lib/notifications';
import { currentAskInputs, isFirstVisit, makeRiseDetector, markNotifyAsked, shouldAskNotify } from '../lib/notifyAsk';
import { ticketKey, type Ticket } from '../lib/read';
import { onProgressEvent } from '../lib/stream';

const btn = 'inline-flex h-11 items-center justify-center rounded-[10px] px-[18px] text-[15px] font-bold disabled:opacity-45';

/**
 * W2: asks once, the first time a progress event shows a check running while the app is open. Never on a first
 * visit. "Notify me" runs enablePush; a refusal is explained here and again by S3.
 */
export function NotifyAsk() {
  const client = useQueryClient();
  const titleId = useId();
  const cardRef = useRef<HTMLElement>(null);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState('');

  useEffect(() => {
    // The first visit is decided, and the marker set, as the app starts, not when a check first rises.
    isFirstVisit();
    const rose = makeRiseDetector();
    return onProgressEvent((e) => {
      const known = client.getQueryData<Ticket>(ticketKey(e.item_id))?.progress?.check_count;
      if (rose(e.item_id, e.check_count, known) && shouldAskNotify(currentAskInputs())) setOpen(true);
    });
  }, [client]);

  // The card appears while the learner reads something else: do not steal focus, but keep it when it is already inside.
  useEffect(() => {
    if (open) cardRef.current?.querySelector('button')?.focus({ preventScroll: true });
  }, [open]);

  if (!open) return null;

  function close() {
    markNotifyAsked();
    setOpen(false);
  }

  async function notify() {
    setBusy(true);
    const result = await enablePush();
    setBusy(false);
    if (result === 'subscribed') {
      void client.invalidateQueries({ queryKey: SUBSCRIPTIONS_KEY });
      close();
      return;
    }
    markNotifyAsked();
    setNote(
      result === 'denied'
        ? 'Notifications are blocked in your browser. Settings explains how to turn them on.'
        : 'Could not turn on notifications. You can try again from Settings.',
    );
  }

  return (
    <section ref={cardRef} aria-labelledby={titleId} className="mb-3.5 flex flex-col gap-3 rounded-2xl border border-accentink bg-surface p-4">
      <div className="flex items-start gap-3">
        <span className="inline-flex size-10 flex-none items-center justify-center rounded-xl bg-accentsoft text-accentink" aria-hidden="true">
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
            <path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9" />
            <path d="M10.3 21a1.9 1.9 0 0 0 3.4 0" />
          </svg>
        </span>
        <div className="flex flex-col gap-1.5">
          <h2 id={titleId} className="m-0 text-base font-extrabold">
            Want a ping when it finishes?
          </h2>
          <p className="m-0 text-sm leading-[1.55] text-fg2">Only your own checks, new tickets and exams. No streak reminders. Change it any time in Settings.</p>
        </div>
      </div>
      {note ? (
        <>
          <p role="status" className="m-0 text-[13px] font-semibold text-fg2">
            {note}
          </p>
          <button type="button" onClick={() => setOpen(false)} className={`${btn} self-start border border-line bg-surface text-fg`}>
            Got it
          </button>
        </>
      ) : (
        <div className="flex gap-2.5">
          <button type="button" onClick={() => void notify()} disabled={busy} aria-busy={busy} className={`${btn} bg-accent text-accentfg`}>
            Notify me
          </button>
          <button type="button" onClick={close} disabled={busy} className={`${btn} bg-transparent text-fg2`}>
            No thanks
          </button>
        </div>
      )}
    </section>
  );
}
