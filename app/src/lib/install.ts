import { useSyncExternalStore } from 'react';
import { readStored, writeStored } from './storage';

/** W1: "Not now" is remembered for 30 days. */
export const INSTALL_SNOOZE_MS = 30 * 24 * 60 * 60 * 1000;
export const INSTALL_DISMISSED_KEY = 'dojo.install.dismissed';
const PHONE_QUERY = '(max-width: 767px)';

interface InstallPromptEvent extends Event {
  prompt(): Promise<void>;
  userChoice: Promise<{ outcome: 'accepted' | 'dismissed' }>;
}

let deferred: InstallPromptEvent | null = null;
let installed = false;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((fn) => fn());

/** Call once at startup: Chrome fires beforeinstallprompt early, before any component mounts. */
export function captureInstallPrompt(target: Window = window): void {
  target.addEventListener('beforeinstallprompt', (e) => {
    e.preventDefault();
    deferred = e as InstallPromptEvent;
    emit();
  });
  target.addEventListener('appinstalled', () => {
    deferred = null;
    installed = true;
    emit();
  });
}

export function canPromptInstall(): boolean {
  return deferred !== null;
}

/** Runs Chrome's install prompt. True when the learner accepted. */
export async function promptInstall(): Promise<boolean> {
  const event = deferred;
  if (!event) return false;
  deferred = null;
  emit();
  try {
    await event.prompt();
    return (await event.userChoice).outcome === 'accepted';
  } catch {
    return false;
  }
}

export function isStandalone(): boolean {
  const nav = navigator as Navigator & { standalone?: boolean };
  return nav.standalone === true || (window.matchMedia?.('(display-mode: standalone)').matches ?? false);
}

export function isPhoneWidth(): boolean {
  return window.matchMedia?.(PHONE_QUERY).matches ?? false;
}

export function isIPhone(ua: string = navigator.userAgent): boolean {
  return /iPhone|iPad|iPod/.test(ua);
}

export function snoozeInstall(now: number = Date.now()): void {
  writeStored(INSTALL_DISMISSED_KEY, String(now));
}

export function installSnoozed(now: number = Date.now()): boolean {
  const at = Number(readStored(INSTALL_DISMISSED_KEY));
  return Number.isFinite(at) && at > 0 && now - at < INSTALL_SNOOZE_MS;
}

export interface InstallInputs {
  firstPass: boolean;
  phone: boolean;
  standalone: boolean;
  snoozed: boolean;
  iPhone: boolean;
  canPrompt: boolean;
}

/** The sheet needs a way to install: Chrome's prompt, or the iPhone line. Elsewhere there is nothing to offer. */
export function shouldShowInstall(i: InstallInputs): boolean {
  return i.firstPass && i.phone && !i.standalone && !i.snoozed && (i.canPrompt || i.iPhone);
}

function subscribe(fn: () => void): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

/** Whether Chrome's install prompt is available now (live: it can arrive after the page loads). */
export function useCanPromptInstall(): boolean {
  return useSyncExternalStore(subscribe, canPromptInstall, () => false);
}

export function useInstalled(): boolean {
  return useSyncExternalStore(subscribe, () => installed, () => false);
}

/** Test hook. */
export function resetInstallState(): void {
  deferred = null;
  installed = false;
}
