import { apiFetch } from './api';
import { readStored, removeStored, writeStored } from './storage';

export type PushResult = 'subscribed' | 'denied' | 'unsupported' | 'failed';

const READY_MS = 5000;
const THIS_BROWSER_KEY = 'dojo.push.this-browser';

/** The API row id POST /v1/push/subscriptions answered, kept with the endpoint it was made for. */
export function saveThisBrowser(id: string, endpoint: string): void {
  writeStored(THIS_BROWSER_KEY, JSON.stringify({ id, endpoint }));
}

export function clearThisBrowser(): void {
  removeStored(THIS_BROWSER_KEY);
}

/**
 * The API row that belongs to this browser, or null when unknown: nothing stored, storage unreadable, or the
 * stored endpoint is not the one the browser holds now (the subscription was replaced).
 */
export async function thisBrowserRowId(): Promise<string | null> {
  try {
    const raw = readStored(THIS_BROWSER_KEY);
    if (!raw) return null;
    const saved = JSON.parse(raw) as { id?: unknown; endpoint?: unknown };
    if (typeof saved.id !== 'string' || typeof saved.endpoint !== 'string' || !pushSupported()) return null;
    const sub = await (await readyRegistration())?.pushManager.getSubscription();
    return sub && sub.endpoint === saved.endpoint ? saved.id : null;
  } catch {
    return null;
  }
}

/** Browser support: Notification, a service worker and the Push API. */
export function pushSupported(): boolean {
  return typeof Notification !== 'undefined' && typeof navigator !== 'undefined' && 'serviceWorker' in navigator && typeof PushManager !== 'undefined';
}

export function base64urlToBytes(value: string): Uint8Array<ArrayBuffer> {
  const b64 = value.replace(/-/g, '+').replace(/_/g, '/');
  const bin = atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4));
  const out = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function sameBytes(a: ArrayBuffer | null | undefined, b: Uint8Array): boolean {
  if (!a || a.byteLength !== b.length) return false;
  const x = new Uint8Array(a);
  return x.every((v, i) => v === b[i]);
}

/** A short label for S3 "On this phone", built from the user agent: "Safari on iPhone". 1 to 64 printable characters. */
export function deviceLabel(ua: string = typeof navigator === 'undefined' ? '' : navigator.userAgent): string {
  const device = /iPhone/.test(ua)
    ? 'iPhone'
    : /iPad/.test(ua)
      ? 'iPad'
      : /Android/.test(ua)
        ? 'Android'
        : /Windows/.test(ua)
          ? 'Windows'
          : /Macintosh|Mac OS X/.test(ua)
            ? 'Mac'
            : /CrOS/.test(ua)
              ? 'Chromebook'
              : /Linux/.test(ua)
                ? 'Linux'
                : '';
  // Order matters: Edge and Opera carry "Chrome", every iOS browser carries "Safari", Chrome on iOS says CriOS.
  const browser = /Edg(e|A|iOS)?\//.test(ua)
    ? 'Edge'
    : /OPR\/|Opera/.test(ua)
      ? 'Opera'
      : /SamsungBrowser/.test(ua)
        ? 'Samsung Internet'
        : /Firefox\/|FxiOS/.test(ua)
          ? 'Firefox'
          : /Chrome\/|CriOS/.test(ua)
            ? 'Chrome'
            : /Safari\//.test(ua)
              ? 'Safari'
              : '';
  if (browser && device) return `${browser} on ${device}`;
  return browser || device || 'This browser';
}

async function readyRegistration(): Promise<ServiceWorkerRegistration | null> {
  const timeout = new Promise<null>((resolve) => setTimeout(() => resolve(null), READY_MS));
  return Promise.race([navigator.serviceWorker.ready, timeout]).catch(() => null);
}

async function fetchKey(): Promise<Uint8Array<ArrayBuffer> | null> {
  const res = await apiFetch('/v1/push/key');
  if (!res.ok) return null;
  const body = (await res.json()) as { public_key?: unknown };
  return typeof body.public_key === 'string' ? base64urlToBytes(body.public_key) : null;
}

/** Subscribes with the key in hand and tells the API. Permission must already be granted. Returns false on any failure. */
async function subscribeAndRegister(reg: ServiceWorkerRegistration, key: Uint8Array<ArrayBuffer>): Promise<boolean> {
  let sub: PushSubscription;
  try {
    sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
  } catch {
    return false;
  }
  const json = sub.toJSON();
  const p256dh = json.keys?.p256dh;
  const auth = json.keys?.auth;
  let registered = false;
  if (json.endpoint && p256dh && auth) {
    try {
      const res = await apiFetch('/v1/push/subscriptions', {
        method: 'POST',
        body: JSON.stringify({
          endpoint: json.endpoint,
          keys: { p256dh, auth },
          device_label: deviceLabel(),
          time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        }),
      });
      registered = res.status === 201;
      if (registered) {
        const row = (await res.json().catch(() => null)) as { id?: unknown } | null;
        if (row && typeof row.id === 'string') saveThisBrowser(row.id, json.endpoint);
        else clearThisBrowser();
      }
    } catch {
      registered = false;
    }
  }
  if (!registered) {
    // A browser subscription the server does not know would only hold a dead endpoint.
    await sub.unsubscribe().catch(() => false);
    return false;
  }
  return true;
}

/**
 * Turns push on for this browser: asks for permission, subscribes with the API's key and registers the subscription
 * (W2 and S3). Never throws, never logs; the result says what happened.
 */
export async function enablePush(): Promise<PushResult> {
  if (!pushSupported()) return 'unsupported';
  try {
    const permission = Notification.permission === 'granted' ? 'granted' : await Notification.requestPermission();
    if (permission !== 'granted') return 'denied';
    const reg = await readyRegistration();
    if (!reg) return 'failed';
    const key = await fetchKey();
    if (!key) return 'failed';
    // A subscription made with another key cannot be reused; subscribe() would throw on it.
    const existing = await reg.pushManager.getSubscription();
    if (existing && !sameBytes(existing.options.applicationServerKey, key)) await existing.unsubscribe();
    return (await subscribeAndRegister(reg, key)) ? 'subscribed' : 'failed';
  } catch {
    return 'failed';
  }
}

/** Drops this browser's push subscription, if it has one. Never throws; a browser with none is already off. */
export async function unsubscribeThisBrowser(): Promise<void> {
  if (!pushSupported()) return;
  try {
    const sub = await (await readyRegistration())?.pushManager.getSubscription();
    await sub?.unsubscribe();
    clearThisBrowser();
  } catch {
    // The browser keeps a subscription the API no longer lists; the API sends it nothing.
  }
}

let synced = false;

/**
 * App start: a key rotation changes the API's VAPID key, so a granted browser whose subscription was made with
 * another key subscribes again with the current one. Never prompts. Runs once per page load. A row missing from
 * the API is deliberately not a trigger: it also means "turned off from another device" or another learner.
 * Answers true when it registered a new subscription, so the caller can refresh the list.
 */
export async function resubscribeIfStale(): Promise<boolean> {
  if (synced || !pushSupported() || Notification.permission !== 'granted') return false;
  synced = true;
  try {
    const reg = await readyRegistration();
    const sub = await reg?.pushManager.getSubscription();
    if (!reg || !sub) return false;
    const key = await fetchKey();
    if (!key || sameBytes(sub.options.applicationServerKey, key)) return false;
    await sub.unsubscribe();
    return await subscribeAndRegister(reg, key);
  } catch {
    // Offline or refused: the next page load tries again.
    return false;
  }
}

/** Test hook: lets a new test run resubscribeIfStale again. */
export function resetPushSync(): void {
  synced = false;
}
