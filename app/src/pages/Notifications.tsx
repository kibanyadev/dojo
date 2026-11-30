import { useCallback, useEffect, useId, useRef, useState, type FocusEvent } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { SettingsLayout } from '../components/SettingsLayout';
import { ME_KEY, type Me } from '../lib/me';
import {
  KIND_COPY,
  KIND_ORDER,
  NOTIFICATIONS_KEY,
  NOTIF_MESSAGES,
  NotifError,
  SUBSCRIPTIONS_KEY,
  deleteSubscription,
  fetchNotifications,
  fetchSubscriptions,
  pushPermission,
  putNotifications,
  type Channel,
  type NotifFailure,
  type PrefChanges,
  type PushSubscriptionRow,
} from '../lib/notifications';
import { clearThisBrowser, thisBrowserRowId, unsubscribeThisBrowser, type PushResult } from '../lib/push';

export const SAVE_DEBOUNCE_MS = 800;
/** The shared write budget is 10 a minute: after a 429, wait this long before sending the batch again. */
export const RATE_RETRY_MS = 6000;
const MAX_RATE_RETRIES = 3;

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const title = 'm-0 text-base font-extrabold';
const body = 'm-0 text-sm leading-[1.55] text-fg2';
const textButton =
  'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-transparent px-3.5 text-sm font-bold text-fg2 hover:text-fg disabled:opacity-45 md:h-9';

function merge(into: PrefChanges, from: PrefChanges): PrefChanges {
  const out: PrefChanges = { ...into };
  for (const [kind, c] of Object.entries(from)) out[kind] = { ...out[kind], ...c };
  return out;
}

/**
 * Collects toggles and sends them as one PUT after a pause, so a run of clicks spends one write of the shared
 * budget. `edits` is what the page shows over the server's answer until it lands.
 */
function useBatchedPrefs(onSignedOut: () => void) {
  const queryClient = useQueryClient();
  const [edits, setEdits] = useState<PrefChanges>({});
  const [status, setStatus] = useState<{ kind: 'saved' | 'error'; text: string } | null>(null);
  const pending = useRef<PrefChanges>({});
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const inflight = useRef(false);
  const retries = useRef(0);
  // A 429 backoff holds every send until its own timer fires; `mounted` keeps a late answer off the screen.
  const backoff = useRef(false);
  const mounted = useRef(true);
  const flushRef = useRef<(fromBackoff?: boolean) => Promise<void>>(async () => {});

  const flush = useCallback(async (fromBackoff = false): Promise<void> => {
    if (backoff.current && !fromBackoff) return;
    backoff.current = false;
    if (timer.current) clearTimeout(timer.current);
    timer.current = null;
    if (inflight.current || Object.keys(pending.current).length === 0) return;
    const batch = pending.current;
    pending.current = {};
    inflight.current = true;
    const result = await putNotifications(batch);
    inflight.current = false;
    if (result.ok) {
      retries.current = 0;
      queryClient.setQueryData(NOTIFICATIONS_KEY, result.data);
      if (mounted.current) {
        setEdits(pending.current);
        setStatus({ kind: 'saved', text: 'Saved.' });
      }
    } else if (result.reason === 'rate_limited' && retries.current < MAX_RATE_RETRIES) {
      retries.current += 1;
      pending.current = merge(batch, pending.current);
      if (mounted.current) setStatus({ kind: 'error', text: NOTIF_MESSAGES.rate_limited });
      backoff.current = true;
      timer.current = setTimeout(() => void flushRef.current(true), RATE_RETRY_MS);
      return;
    } else {
      retries.current = 0;
      if (!mounted.current) return;
      setEdits(pending.current);
      if (result.reason === 'signed_out') onSignedOut();
      else setStatus({ kind: 'error', text: NOTIF_MESSAGES[result.reason] });
    }
    if (Object.keys(pending.current).length > 0) timer.current = setTimeout(() => void flushRef.current(), SAVE_DEBOUNCE_MS);
  }, [queryClient, onSignedOut]);

  useEffect(() => {
    flushRef.current = flush;
  }, [flush]);

  const toggle = useCallback(
    (kind: string, channel: Channel, value: boolean) => {
      const change: PrefChanges = { [kind]: { [channel]: value } };
      pending.current = merge(pending.current, change);
      setEdits((cur) => merge(cur, change));
      setStatus(null);
      if (backoff.current) return;
      if (timer.current) clearTimeout(timer.current);
      timer.current = setTimeout(() => void flushRef.current(), SAVE_DEBOUNCE_MS);
    },
    [],
  );

  // Leaving the page sends what is waiting.
  useEffect(
    () => {
      mounted.current = true;
      return () => {
        mounted.current = false;
        if (backoff.current) return;
        if (timer.current) clearTimeout(timer.current);
        void flush();
      };
    },
    [flush],
  );

  return { edits, status, toggle, flush };
}

function Switch({ label, hint, checked, onChange }: { label: string; hint: string; checked: boolean; onChange: (v: boolean) => void }) {
  const hintId = useId();
  return (
    <label className="flex items-center justify-between gap-4 border-t border-line py-3.5">
      <span className="flex flex-col gap-0.5">
        <span className="text-sm font-bold">{label}</span>
        <span id={hintId} className="text-[13px] text-muted">
          {hint}
        </span>
      </span>
      <input
        type="checkbox"
        role="switch"
        aria-checked={checked}
        aria-describedby={hintId}
        checked={checked}
        onChange={(e) => onChange(e.target.checked)}
        className="peer absolute size-px opacity-0"
      />
      <span
        aria-hidden="true"
        className={`relative h-6 w-10 flex-none rounded-full peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accentink ${checked ? 'bg-accent' : 'bg-line'}`}
      >
        <span className={`absolute top-[3px] size-[18px] rounded-full bg-white ${checked ? 'right-[3px]' : 'left-[3px]'}`} />
      </span>
    </label>
  );
}

function DeviceActions({
  subscriptions,
  thisId,
  onTurnedOff,
  onFailure,
}: {
  subscriptions: PushSubscriptionRow[];
  thisId: string | null;
  onTurnedOff: () => void;
  onFailure: (r: NotifFailure) => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  async function turnOff(id: string) {
    setBusy(id);
    // The subscription may have rotated since render: ask again now. An id the list does not hold counts as unknown.
    const known = await thisBrowserRowId();
    const current = known && subscriptions.some((s) => s.id === known) ? known : null;
    const result = await deleteSubscription(id);
    // With this browser's row known, only that row drops the browser subscription. With it unknown, the list
    // cannot say which row is this browser: once the last row is gone drop it, otherwise leave it alone.
    const dropsBrowser = current ? id === current : subscriptions.length === 1;
    if (result.ok && dropsBrowser) await unsubscribeThisBrowser();
    if (result.ok && result.gone && id === known) clearThisBrowser();
    setBusy(null);
    if (result.ok) onTurnedOff();
    else onFailure(result.reason);
  }
  return (
    <div className="flex flex-wrap items-center gap-x-2">
      {subscriptions.map((s) => {
        const mine = s.id === thisId;
        return (
          <span key={s.id} className="inline-flex items-center gap-1">
            {mine && <span className="rounded-full border border-line px-2 py-0.5 text-xs font-bold text-fg2">This browser</span>}
            <button
              type="button"
              disabled={busy === s.id}
              aria-label={mine ? `Turn off on this phone: ${s.device_label} (this browser)` : subscriptions.length > 1 ? `Turn off on this phone: ${s.device_label}` : undefined}
              onClick={() => void turnOff(s.id)}
              className={textButton}
            >
              Turn off on this phone
            </button>
          </span>
        );
      })}
    </div>
  );
}

/**
 * S3 settings page. `onEnablePush` is the W2 permission-and-subscribe helper (`enablePush`).
 * Without it the page only explains the state and never subscribes.
 */
export function Notifications({ me, onEnablePush }: { me: Me; onEnablePush?: () => Promise<PushResult> }) {
  const queryClient = useQueryClient();
  const signOut = useCallback(() => queryClient.setQueryData(ME_KEY, null), [queryClient]);
  const prefs = useQuery({ queryKey: NOTIFICATIONS_KEY, queryFn: fetchNotifications, retry: false });
  const subs = useQuery({ queryKey: SUBSCRIPTIONS_KEY, queryFn: fetchSubscriptions, retry: false });
  const { edits, status, toggle, flush } = useBatchedPrefs(signOut);
  const [deviceError, setDeviceError] = useState<NotifFailure | null>(null);
  const [permission, setPermission] = useState(pushPermission);
  const [enabling, setEnabling] = useState(false);
  const [enableFailed, setEnableFailed] = useState(false);
  const [thisId, setThisId] = useState<string | null>(null);

  // The stored row id for this browser. It only counts while the current list holds it; storage is never
  // cleared for being absent (the list can be a stale cache, or another learner's on a shared device).
  useEffect(() => {
    if (!subs.isSuccess) return;
    let live = true;
    void thisBrowserRowId().then((id) => {
      if (live) setThisId(id);
    });
    return () => {
      live = false;
    };
  }, [subs.isSuccess, subs.data]);

  async function enable() {
    if (!onEnablePush) return;
    setEnabling(true);
    setEnableFailed(false);
    const result = await onEnablePush();
    setEnabling(false);
    if (result === 'subscribed') void queryClient.invalidateQueries({ queryKey: SUBSCRIPTIONS_KEY });
    else if (result === 'failed') setEnableFailed(true);
    else setPermission(result);
  }

  const loadReason = prefs.error instanceof NotifError ? prefs.error.reason : 'failed';
  useEffect(() => {
    if (prefs.isError && loadReason === 'signed_out') signOut();
  }, [prefs.isError, loadReason, signOut]);

  function onBlur(e: FocusEvent<HTMLDivElement>) {
    if (!e.currentTarget.contains(e.relatedTarget)) void flush();
  }

  function rows(channel: Channel) {
    if (!prefs.data) return [];
    return KIND_ORDER.flatMap((kind) => {
      const p = prefs.data.prefs.find((x) => x.kind === kind);
      const copy = KIND_COPY[kind];
      const hint = copy?.[channel];
      if (!p || p[channel] === null || p[channel] === undefined || !copy || !hint) return [];
      const value = edits[kind]?.[channel] ?? (p[channel] as boolean);
      return [<Switch key={`${channel}-${kind}`} label={copy.label} hint={hint} checked={value} onChange={(v) => toggle(kind, channel, v)} />];
    });
  }

  const subscribed = subs.data ?? [];
  let device;
  if (permission === 'unsupported') device = 'This browser cannot receive push notifications.';
  else if (permission === 'denied')
    device =
      'Notifications are blocked for this site, so push cannot reach this phone. Allow notifications for this site in your browser or phone settings, then reload this page.';
  else if (subs.isSuccess && subscribed.length === 0) device = 'Push is off on this phone.';
  else device = '';

  let content;
  if (prefs.isPending) {
    content = (
      <p role="status" className={`${body} text-muted`}>
        Loading...
      </p>
    );
  } else if (prefs.isError) {
    content = (
      <div role="alert" className="flex flex-wrap items-center justify-between gap-2.5 rounded-2xl border border-line bg-surface p-5">
        <p className={body}>{NOTIF_MESSAGES[loadReason]}</p>
        {loadReason !== 'signed_out' && (
          <button type="button" onClick={() => void prefs.refetch()} className={textButton}>
            Retry
          </button>
        )}
      </div>
    );
  } else {
    const labels = subscribed.map((s) => s.device_label).join(', ');
    content = (
      <>
        <section className={card} aria-labelledby="notif-phone">
          <h2 id="notif-phone" className={title}>
            On this phone
          </h2>
          <p className={body}>Push notifications from the installed app.{labels ? ` ${labels}.` : ''}</p>
          {device && (
            <p role="status" className={body}>
              {device}
              {permission !== 'denied' && permission !== 'unsupported' && !onEnablePush && subs.isSuccess && subscribed.length === 0
                ? ' You will be asked the first time a check runs while the app is open.'
                : ''}
            </p>
          )}
          {onEnablePush && permission !== 'denied' && permission !== 'unsupported' && subs.isSuccess && subscribed.length === 0 && (
            <div>
              <button
                type="button"
                disabled={enabling}
                onClick={() => void enable()}
                className="inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg disabled:opacity-45"
              >
                Notify me
              </button>
            </div>
          )}
          {enableFailed && <p className="m-0 text-[13px] font-semibold text-bad">{NOTIF_MESSAGES.failed}</p>}
          {rows('push')}
          {subscribed.length > 0 && (
            <DeviceActions
              subscriptions={subscribed}
              thisId={thisId}
              onFailure={(r) => (r === 'signed_out' ? signOut() : setDeviceError(r))}
              onTurnedOff={() => {
                setDeviceError(null);
                void queryClient.invalidateQueries({ queryKey: SUBSCRIPTIONS_KEY });
              }}
            />
          )}
          {deviceError && <p className="m-0 text-[13px] font-semibold text-bad">{deviceError === 'failed' ? 'Could not turn off push on this phone. Please try again.' : NOTIF_MESSAGES[deviceError]}</p>}
        </section>
        <section className={card} aria-labelledby="notif-email">
          <h2 id="notif-email" className={title}>
            Email
          </h2>
          {rows('email')}
        </section>
        <section className={card}>
          <p className={body}>We never send streak guilt or &quot;you have not practiced&quot; emails. If you stop, we stay quiet.</p>
        </section>
      </>
    );
  }

  return (
    <SettingsLayout me={me}>
      <div className="flex flex-col gap-4" onBlur={onBlur}>
        {content}
        <p role="status" aria-live="polite" className={`m-0 text-[13px] font-semibold empty:hidden ${status?.kind === 'error' ? 'text-bad' : 'text-ok'}`}>
          {status?.text ?? ''}
        </p>
      </div>
    </SettingsLayout>
  );
}
