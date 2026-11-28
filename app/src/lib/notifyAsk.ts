import { readStored, writeStored } from './storage';
import { pushSupported } from './push';

export const NOTIFY_ASKED_KEY = 'dojo.notify.asked';
export const VISITED_KEY = 'dojo.visited';

/**
 * True when this browser had no earlier visit. Reads the marker, then sets it, once per page load; the answer
 * stays for the whole page so a later check in the same first visit never asks either.
 */
let firstVisit: boolean | undefined;
export function isFirstVisit(): boolean {
  if (firstVisit === undefined) {
    firstVisit = readStored(VISITED_KEY) === null;
    writeStored(VISITED_KEY, '1');
  }
  return firstVisit;
}

export function resetVisit(): void {
  firstVisit = undefined;
}

export function notifyAsked(): boolean {
  return readStored(NOTIFY_ASKED_KEY) !== null;
}

export function markNotifyAsked(): void {
  writeStored(NOTIFY_ASKED_KEY, '1');
}

/**
 * Tracks check_count per ticket and says when a progress event shows it rising. The first event for a ticket has
 * no earlier count to compare with, so it takes `known` (the cached ticket's count) and, without one, only records.
 */
export function makeRiseDetector() {
  const seen = new Map<string, number>();
  return (itemId: string, count: number | null, known: number | null | undefined): boolean => {
    if (count === null) return false;
    const before = seen.get(itemId) ?? known ?? null;
    seen.set(itemId, count);
    return before !== null && count > before;
  };
}

export interface AskInputs {
  visible: boolean;
  firstVisit: boolean;
  asked: boolean;
  supported: boolean;
  permission: NotificationPermission | 'unsupported';
}

/** W2: only a visible app, never the first visit, once, and only while the browser has not decided. */
export function shouldAskNotify(i: AskInputs): boolean {
  return i.visible && !i.firstVisit && !i.asked && i.supported && i.permission === 'default';
}

export function currentAskInputs(): AskInputs {
  const supported = pushSupported();
  return {
    visible: document.visibilityState === 'visible',
    firstVisit: isFirstVisit(),
    asked: notifyAsked(),
    supported,
    permission: supported ? Notification.permission : 'unsupported',
  };
}
