import { useCallback, useEffect, useRef, useState } from 'react';
import { saveAnswer, type SaveResult } from './exam';

export type SaveState = 'saving' | 'saved' | 'failed' | 'rejected';
export interface Seed {
  body: string;
  saved_at?: string;
}
export interface AnswerOptions {
  paused: boolean;
  onStopped: () => void;
  onSignedOut: () => void;
  /** The request that saves one box; the exam answers by default, or the defend answers. */
  save?: (code: string, body: string, keepalive: boolean) => Promise<SaveResult>;
  /** A box whose UTF-8 length passes this is never sent; `tooLong` says so. */
  maxBytes?: number;
}

export const DEBOUNCE_MS = 2000;
export const MAX_WAIT_MS = 10000;
export const MIN_GAP_MS = 2000;
export const BUCKET_BURST = 10;
const BUCKET_REFILL_MS = 1000;
const RETRY_MS = 5000;
const LIMITED_MS = 15000;
const BACKOFF_CAP_MS = 60000;
const KEEPALIVE_BUDGET = 60000;

/**
 * The answer boxes: a draft per item, saved 2 s after typing stops (at most 10 s while it goes on) and when focus leaves (R57).
 * One request at a time per box, 2 s apart (30 a minute), and 60 a minute across boxes, under the learner's 120.
 * The server's text only seeds a box that has no draft yet.
 * A 409 `exam_not_running` holds the drafts and calls `onStopped`; it clears when a pause ends, and the drafts are sent again.
 */
export function useAnswers(seed: Record<string, Seed>, { paused, onStopped, onSignedOut, save, maxBytes }: AnswerOptions) {
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [saved, setSaved] = useState<Record<string, string>>({});
  const [states, setStates] = useState<Record<string, SaveState>>({});
  const [blocked, setBlocked] = useState(false);
  const seedRef = useRef(seed);
  const hooks = useRef({ onStopped, onSignedOut, save });
  const latest = useRef<Record<string, string>>({});
  const sent = useRef<Record<string, string>>({});
  const timers = useRef<Record<string, ReturnType<typeof setTimeout>>>({});
  const dirtySince = useRef<Record<string, number>>({});
  const lastStart = useRef<Record<string, number>>({});
  const notBefore = useRef<Record<string, number>>({});
  const fails = useRef<Record<string, number>>({});
  const flying = useRef(new Map<string, Promise<void>>());
  const inflight = useRef<Record<string, string>>({});
  const rejected = useRef(new Set<string>());
  const bucket = useRef({ tokens: BUCKET_BURST, at: 0 });
  const pausedRef = useRef(paused);
  const blockedRef = useRef(false);
  const signedOut = useRef(false);
  const gone = useRef(false);
  const maxRef = useRef(maxBytes);
  const over = useCallback((text: string | undefined) => maxRef.current !== undefined && text !== undefined && new TextEncoder().encode(text).length > maxRef.current, []);

  useEffect(() => {
    seedRef.current = seed;
    hooks.current = { onStopped, onSignedOut, save };
    maxRef.current = maxBytes;
  });

  const again = useRef<(code: string, mode: 'timed' | 'now' | 'unload') => Promise<void>>(async () => {});
  const dirty = useCallback((code: string) => latest.current[code] !== undefined && latest.current[code] !== (sent.current[code] ?? seedRef.current[code]?.body ?? ''), []);
  const halted = useCallback(() => blockedRef.current || pausedRef.current || signedOut.current, []);
  const tokenWait = useCallback(() => {
    const b = bucket.current;
    const now = Date.now();
    b.tokens = Math.min(BUCKET_BURST, b.tokens + (now - b.at) / BUCKET_REFILL_MS);
    b.at = now;
    return b.tokens >= 1 ? 0 : Math.ceil((1 - b.tokens) * BUCKET_REFILL_MS);
  }, []);

  const run = useCallback(async (code: string, mode: 'timed' | 'now' | 'unload'): Promise<void> => {
    clearTimeout(timers.current[code]);
    if (halted() || rejected.current.has(code) || !dirty(code) || over(latest.current[code])) return;
    const pending = flying.current.get(code);
    if (pending) {
      if (mode === 'now') {
        await pending;
        return again.current(code, mode);
      }
      if (mode === 'timed' || inflight.current[code] === latest.current[code]) return;
    }
    // Tab flapping must not resend at once while a box keeps failing: the backoff holds for an unload save too.
    if (mode === 'unload' && (fails.current[code] ?? 0) > 0 && Date.now() < (notBefore.current[code] ?? 0)) return;
    if (mode === 'timed') {
      const now = Date.now();
      const wait = Math.max((lastStart.current[code] ?? -Infinity) + MIN_GAP_MS, notBefore.current[code] ?? 0, now + tokenWait()) - now;
      if (wait > 0) {
        timers.current[code] = setTimeout(() => void again.current(code, 'timed'), wait);
        return;
      }
    }
    const body = latest.current[code]!;
    if (mode === 'timed') bucket.current.tokens -= 1;
    lastStart.current[code] = Date.now();
    delete dirtySince.current[code];
    setStates((s) => ({ ...s, [code]: 'saving' }));
    const keepalive = mode === 'unload' && new TextEncoder().encode(body).length + 100 <= KEEPALIVE_BUDGET;
    const request: Promise<void> = (hooks.current.save ?? saveAnswer)(code, body, keepalive).then((result) => {
      // An unload save can overtake this one: only the newest request for a box updates its state.
      if (flying.current.get(code) !== request) return;
      flying.current.delete(code);
      if (result.ok) {
        fails.current[code] = 0;
        sent.current[code] = body;
        setSaved((s) => ({ ...s, [code]: result.saved_at }));
        setStates((s) => ({ ...s, [code]: 'saved' }));
        if (latest.current[code] !== body && !gone.current) {
          dirtySince.current[code] = Date.now();
          timers.current[code] = setTimeout(() => void again.current(code, 'timed'), DEBOUNCE_MS);
        }
      } else if (result.reason === 'not_running') {
        blockedRef.current = true;
        setBlocked(true);
        setStates((s) => ({ ...s, [code]: 'failed' }));
        hooks.current.onStopped();
      } else if (result.reason === 'signed_out') {
        signedOut.current = true;
        setStates((s) => ({ ...s, [code]: 'failed' }));
        hooks.current.onSignedOut();
      } else if (result.reason === 'not_found') {
        rejected.current.add(code);
        setStates((s) => ({ ...s, [code]: 'rejected' }));
      } else {
        const n = (fails.current[code] = (fails.current[code] ?? 0) + 1);
        const wait = Math.min(BACKOFF_CAP_MS, (result.reason === 'rate_limited' ? LIMITED_MS : RETRY_MS) * 2 ** (n - 1));
        notBefore.current[code] = Date.now() + wait;
        setStates((s) => ({ ...s, [code]: 'failed' }));
        if (!gone.current) timers.current[code] = setTimeout(() => void again.current(code, 'timed'), wait);
      }
    });
    inflight.current[code] = body;
    flying.current.set(code, request);
    return request;
  }, [dirty, halted, tokenWait, over]);

  useEffect(() => {
    again.current = run;
  }, [run]);

  const change = useCallback(
    (code: string, text: string) => {
      latest.current[code] = text;
      setDrafts((d) => ({ ...d, [code]: text }));
      const now = Date.now();
      dirtySince.current[code] ??= now;
      clearTimeout(timers.current[code]);
      timers.current[code] = setTimeout(() => void run(code, 'timed'), Math.min(DEBOUNCE_MS, Math.max(0, dirtySince.current[code] + MAX_WAIT_MS - now)));
    },
    [run],
  );

  const flush = useCallback((code: string) => run(code, 'timed'), [run]);
  const flushAll = useCallback(async () => {
    await Promise.all(Object.keys(latest.current).map((c) => run(c, 'now')));
  }, [run]);

  useEffect(() => {
    const was = pausedRef.current;
    pausedRef.current = paused;
    if (paused) {
      Object.values(timers.current).forEach(clearTimeout);
    } else if (was) {
      blockedRef.current = false;
      setBlocked(false);
      Object.keys(latest.current).forEach((c) => void run(c, 'now'));
    }
  }, [paused, run]);

  useEffect(() => {
    const unload = () => Object.keys(latest.current).forEach((c) => void run(c, 'unload'));
    const hide = () => {
      if (document.visibilityState === 'hidden') unload();
    };
    window.addEventListener('pagehide', unload);
    document.addEventListener('visibilitychange', hide);
    const pending = timers.current;
    gone.current = false;
    return () => {
      window.removeEventListener('pagehide', unload);
      document.removeEventListener('visibilitychange', hide);
      unload();
      gone.current = true;
      Object.values(pending).forEach(clearTimeout);
    };
  }, [run]);

  const savedAt = (code: string) => saved[code] ?? seed[code]?.saved_at;
  const lastSaved = Object.keys({ ...seed, ...saved })
    .map(savedAt)
    .filter((s): s is string => Boolean(s))
    .sort()
    .at(-1);
  // After a flush, a box still differing from what the server holds, or one the server refused, did not save.
  const unsaved = useCallback(() => Object.keys(latest.current).some((c) => rejected.current.has(c) || dirty(c)), [dirty]);
  return { value: (code: string) => drafts[code] ?? seed[code]?.body ?? '', change, flush, flushAll, unsaved, state: (code: string) => states[code], tooLong: (code: string) => over(drafts[code]), savedAt, lastSaved, stopped: blocked };
}
