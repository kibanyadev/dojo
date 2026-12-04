import { useEffect, useId, useRef, useState } from 'react';
import { useOnboarding } from '../lib/onboarding';
import {
  installSnoozed,
  isIPhone,
  isPhoneWidth,
  isStandalone,
  promptInstall,
  shouldShowInstall,
  snoozeInstall,
  useCanPromptInstall,
  useInstalled,
} from '../lib/install';

const FOCUSABLE = 'button:not([disabled]), a[href]';
const btn = 'flex h-11 items-center justify-center rounded-[10px] px-[18px] text-[15px] font-bold';

/**
 * W1: the install sheet, a bottom sheet on a phone-width screen that is not already installed, once the learner has
 * a first pass. Android and desktop Chrome get the Install button (beforeinstallprompt); iPhone gets the Share line.
 */
export function InstallSheet() {
  const [snoozed, setSnoozed] = useState(() => installSnoozed());
  const canPrompt = useCanPromptInstall();
  const installed = useInstalled();
  const iPhone = isIPhone();
  // Cheap checks first, so a desktop browser or an installed app never reads onboarding for this.
  const possible = !installed && !snoozed && isPhoneWidth() && !isStandalone() && (canPrompt || iPhone);
  const onboarding = useOnboarding(possible);
  const state = onboarding.data?.first_ticket?.state;
  const firstPass = state === 'passed' || state === 'revisit';
  const show = shouldShowInstall({ firstPass, phone: isPhoneWidth(), standalone: isStandalone(), snoozed: snoozed || installed, iPhone, canPrompt });
  if (!show) return null;
  return (
    <Sheet
      canPrompt={canPrompt}
      onNotNow={() => {
        snoozeInstall();
        setSnoozed(true);
      }}
    />
  );
}

function Sheet({ canPrompt, onNotNow }: { canPrompt: boolean; onNotNow: () => void }) {
  const titleId = useId();
  const ref = useRef<HTMLDivElement>(null);
  const closeRef = useRef(onNotNow);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    closeRef.current = onNotNow;
  }, [onNotNow]);

  // Focus moves in, Tab stays inside, Escape is "Not now", and focus goes back to where it was.
  useEffect(() => {
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    ref.current?.querySelector<HTMLElement>('button')?.focus();
    function onKeyDown(e: KeyboardEvent) {
      if (e.key === 'Escape') {
        closeRef.current();
        return;
      }
      if (e.key !== 'Tab') return;
      const items = [...(ref.current?.querySelectorAll<HTMLElement>(FOCUSABLE) ?? [])];
      if (items.length === 0) return;
      const first = items[0]!;
      const last = items[items.length - 1]!;
      const inside = ref.current?.contains(document.activeElement) ?? false;
      if (e.shiftKey && (document.activeElement === first || !inside)) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && (document.activeElement === last || !inside)) {
        e.preventDefault();
        first.focus();
      }
    }
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      opener?.focus();
    };
  }, []);

  async function install() {
    setBusy(true);
    const accepted = await promptInstall();
    setBusy(false);
    // Accepted: appinstalled hides the sheet. Dismissed in Chrome's own prompt counts as "Not now".
    if (!accepted) onNotNow();
  }

  return (
    <div className="fixed inset-0 z-50 flex items-end bg-[rgba(8,9,12,0.45)] md:hidden">
      <div
        ref={ref}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="flex w-full flex-col gap-4 rounded-t-[22px] bg-surface px-5 pt-2.5 pb-[34px] shadow-[0_30px_80px_rgba(17,19,24,0.14)]"
      >
        <span className="h-[5px] w-10 self-center rounded-full bg-line" aria-hidden="true" />
        <div className="flex items-center gap-3.5">
          <div className="flex size-14 flex-none items-center justify-center rounded-[14px] bg-[#6A3DF5]" aria-hidden="true">
            <svg width="39" height="39" viewBox="0 0 64 64">
              <polygon points="29.40,30.01 16.82,43.68 22.87,47.91 32.30,33.88" fill="#FFFFFF" />
              <polygon points="35.69,30.01 48.27,43.80 41.86,47.91 32.79,33.88" fill="#FFFFFF" />
              <polygon points="4.00,21.54 60.00,21.54 60.00,30.49 4.00,30.49" fill="#FFFFFF" />
              <polygon points="23.23,19.97 38.11,16.10 41.98,32.07 26.86,35.69" fill="#0E0F14" />
            </svg>
          </div>
          <div className="flex flex-col gap-0.5">
            <h2 id={titleId} className="m-0 text-[19px] font-extrabold tracking-[-0.3px]">
              Put Stack Dojo on your home screen
            </h2>
            <span className="font-mono text-xs text-muted">one tap to your ticket</span>
          </div>
        </div>
        <p className="m-0 text-sm leading-[1.55] text-fg2">
          Get a ping on your phone when <b>dojo check</b> finishes on your laptop, when a colleague sends a ticket and when an exam opens.
        </p>
        <div className="flex flex-col gap-2.5">
          {canPrompt && (
            <button type="button" onClick={() => void install()} disabled={busy} className={`${btn} bg-accent text-accentfg disabled:opacity-45`}>
              Install Stack Dojo
            </button>
          )}
          <button type="button" onClick={onNotNow} className={`${btn} bg-transparent text-fg2`}>
            Not now
          </button>
        </div>
        <p className="m-0 border-t border-line pt-3.5 text-[13px] leading-[1.6] text-fg2">
          <b>On iPhone:</b> tap Share{' '}
          <svg
            width="16"
            height="16"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
            strokeLinejoin="round"
            aria-hidden="true"
            className="inline align-[-3px]"
          >
            <path d="M12 3v13M7 8l5-5 5 5" />
            <path d="M5 12v8h14v-8" />
          </svg>{' '}
          in Safari, then <b>Add to Home Screen</b>. The button above shows on Android and desktop Chrome.
        </p>
      </div>
    </div>
  );
}
