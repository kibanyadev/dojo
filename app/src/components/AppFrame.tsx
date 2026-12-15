import { useEffect, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router';
import { Logo } from './Logo';
import { NotificationsBell } from './NotificationsBell';
import { TabBar, TopNav } from './PrimaryNav';
import { useLiveData } from '../lib/stream';
import { apiFetch } from '../lib/api';
import { useOffline } from '../lib/offline';
import { clearDataCache } from '../lib/pwa';
import { resubscribeIfStale, thisBrowserRowId, unsubscribeThisBrowser } from '../lib/push';
import { SUBSCRIPTIONS_KEY, deleteSubscription } from '../lib/notifications';
import { InstallSheet } from './InstallSheet';
import { NotifyAsk } from './NotifyAsk';
import type { Me } from '../lib/me';

/** One hard bound on the whole push cleanup, so a stalled request never keeps the learner signed in. */
export const PUSH_DROP_MS = 3000;

/** Best effort and before the session ends: the row delete needs it. A failure or the bound never blocks sign-out. */
async function dropThisBrowserPush(signal: AbortSignal): Promise<void> {
  try {
    const id = await thisBrowserRowId();
    if (id) await deleteSubscription(id, signal);
  } catch {
    // The browser unsubscribe below still stops delivery here.
  }
  await unsubscribeThisBrowser().catch(() => undefined);
}

async function dropThisBrowserPushBounded(): Promise<void> {
  const ctrl = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const bound = new Promise<void>((resolve) => {
    timer = setTimeout(() => {
      ctrl.abort();
      resolve();
    }, PUSH_DROP_MS);
  });
  try {
    await Promise.race([dropThisBrowserPush(ctrl.signal), bound]);
  } finally {
    clearTimeout(timer);
  }
}

/** POST /v1/auth/logout. 204, and 401/404 (already signed out, endpoint not live yet) all mean "go to O1". */
export async function signOut(): Promise<boolean> {
  await dropThisBrowserPushBounded();
  await clearDataCache();
  // Clear again after the request: a read started before it may have cached learner data meanwhile.
  const res = await apiFetch('/v1/auth/logout', { method: 'POST', body: '{}' }).finally(() => clearDataCache());
  return res.status === 204 || res.status === 401 || res.status === 404;
}

/** W4: shown while the page runs on the worker's cached copy. The lab keeps running on the laptop. */
export function OfflineBanner() {
  if (!useOffline()) return null;
  return (
    <div role="status" className="mb-3.5 flex items-start gap-2.5 rounded-[14px] border border-line bg-surface2 px-3.5 py-3 text-sm leading-normal">
      <span className="mt-1.5 size-2.5 flex-none rounded-full bg-[#8A5A00]" aria-hidden="true" />
      <span>
        <b>You are offline.</b> Your lab keeps running on your laptop, and dojo check results show here when you are back.
      </span>
    </div>
  );
}

/** The signed-in shell: header (home, nav, sign out, profile avatar to Settings) around a page. */
export function AppFrame({ me, children }: { me: Me; children: ReactNode }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  // The bell and the Inbox tab badge stay live on every signed-in page.
  useLiveData();
  // A key rotation drops every push subscription; a granted browser quietly subscribes again.
  useEffect(() => {
    void resubscribeIfStale().then((changed) => {
      if (changed) void queryClient.invalidateQueries({ queryKey: SUBSCRIPTIONS_KEY });
    });
  }, [queryClient]);

  async function onSignOut() {
    setBusy(true);
    setFailed(false);
    const ok = await signOut().catch(() => false);
    if (ok) {
      queryClient.clear();
      await navigate('/signin', { replace: true });
      return;
    }
    setBusy(false);
    setFailed(true);
  }

  return (
    <div className="min-h-screen bg-bg font-sans text-fg">
      <header className="border-b border-line bg-bg">
        <div className="mx-auto flex max-w-[1200px] items-center justify-between gap-4 py-2 pr-2 pl-4 md:px-6 md:py-3">
          <div className="flex items-center gap-5 md:gap-[22px]">
            <Link to="/today" aria-label="Stack Dojo, home" className="flex min-h-11 items-center gap-2 text-fg no-underline md:gap-2.5">
              <Logo size={28} stroke={2.66} />
              <span className="font-mono text-base font-semibold md:text-lg">Stack Dojo</span>
            </Link>
            <TopNav />
          </div>
          <div className="flex items-center gap-2.5">
            <NotificationsBell />
            <button
              type="button"
              onClick={onSignOut}
              disabled={busy}
              className="h-11 rounded-[10px] px-3 text-sm font-bold text-fg2 hover:text-fg disabled:opacity-45 md:h-10"
            >
              Sign out
            </button>
            <Link
              to="/settings"
              aria-label={`Settings, @${me.username}`}
              className="inline-flex size-11 items-center justify-center rounded-full md:size-10"
            >
              <span
                className="inline-flex size-[30px] items-center justify-center rounded-full text-[13px] font-extrabold text-white uppercase md:size-8"
                style={{ background: 'var(--hlbg)' }}
                aria-hidden="true"
              >
                {me.username.slice(0, 1)}
              </span>
            </Link>
          </div>
        </div>
      </header>
      <main className="mx-auto max-w-[1200px] px-4 pt-6 pb-28 md:px-6 md:py-9">
        <OfflineBanner />
        <NotifyAsk />
        <p role="status" aria-live="polite" className="m-0 text-[13px] font-semibold text-bad empty:hidden">
          {failed ? 'Could not sign out. Please try again.' : ''}
        </p>
        {children}
      </main>
      <TabBar />
      <InstallSheet />
    </div>
  );
}
