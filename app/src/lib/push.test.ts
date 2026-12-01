// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { base64urlToBytes, deviceLabel, enablePush, resetPushSync, resubscribeIfStale, thisBrowserRowId, unsubscribeThisBrowser } from './push';

const KEY_BYTES = Uint8Array.from({ length: 65 }, (_, i) => i + 1);
const OTHER_BYTES = Uint8Array.from({ length: 65 }, (_, i) => 200 - i);
const b64url = (b: Uint8Array) => btoa(String.fromCharCode(...b)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const KEY = b64url(KEY_BYTES);
const buf = (b: Uint8Array) => b.buffer.slice(b.byteOffset, b.byteOffset + b.byteLength) as ArrayBuffer;

interface FakeSub {
  endpoint: string;
  options: { applicationServerKey: ArrayBuffer | null };
  toJSON: () => unknown;
  unsubscribe: ReturnType<typeof vi.fn>;
}

function fakeSub(endpoint: string, key: Uint8Array | null): FakeSub {
  return {
    endpoint,
    options: { applicationServerKey: key ? buf(key) : null },
    toJSON: () => ({ endpoint, keys: { p256dh: 'P', auth: 'A' } }),
    unsubscribe: vi.fn(async () => true),
  };
}

let existing: FakeSub | null;
let subscribe: ReturnType<typeof vi.fn>;
let requestPermission: ReturnType<typeof vi.fn>;
let calls: { path: string; method: string; body: unknown }[];
let routes: Record<string, () => Response>;

function install(permission: NotificationPermission) {
  existing = null;
  subscribe = vi.fn(async (o: { applicationServerKey: Uint8Array }) => fakeSub('https://fcm.googleapis.com/fcm/send/new', o.applicationServerKey));
  requestPermission = vi.fn(async () => 'granted' as NotificationPermission);
  const N = vi.fn() as unknown as typeof Notification;
  Object.defineProperty(N, 'permission', { get: () => permission, configurable: true });
  (N as unknown as { requestPermission: unknown }).requestPermission = requestPermission;
  vi.stubGlobal('Notification', N);
  vi.stubGlobal('PushManager', class {});
  const reg = { pushManager: { getSubscription: async () => existing, subscribe } };
  Object.defineProperty(navigator, 'serviceWorker', { value: { ready: Promise.resolve(reg) }, configurable: true });
}

beforeEach(() => {
  localStorage.clear();
  resetPushSync();
  calls = [];
  routes = {
    'GET /v1/push/key': () => Response.json({ public_key: KEY }),
    'POST /v1/push/subscriptions': () => Response.json({ id: 'row-1' }, { status: 201 }),
    'GET /v1/push/subscriptions': () => Response.json({ subscriptions: [{ id: 'row-1' }] }),
  };
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init: RequestInit = {}) => {
      const method = init.method ?? 'GET';
      calls.push({ path, method, body: typeof init.body === 'string' ? JSON.parse(init.body) : undefined });
      const route = routes[`${method} ${path}`];
      return route ? route() : new Response('', { status: 404 });
    }),
  );
});
afterEach(() => {
  vi.unstubAllGlobals();
  Reflect.deleteProperty(navigator, 'serviceWorker');
});

describe('deviceLabel', () => {
  it.each([
    ['Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1', 'Safari on iPhone'],
    ['Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/130.0 Mobile/15E148 Safari/604.1', 'Chrome on iPhone'],
    ['Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Mobile Safari/537.36', 'Chrome on Android'],
    ['Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36 Edg/130.0', 'Edge on Windows'],
    ['Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:132.0) Gecko/20100101 Firefox/132.0', 'Firefox on Mac'],
    ['', 'This browser'],
  ])('%#: %s', (ua, label) => {
    expect(deviceLabel(ua)).toBe(label);
    expect(label.length).toBeGreaterThanOrEqual(1);
    expect(label.length).toBeLessThanOrEqual(64);
  });
});

describe('base64urlToBytes', () => {
  it('decodes unpadded base64url', () => {
    expect([...base64urlToBytes(KEY)]).toEqual([...KEY_BYTES]);
  });
});

describe('enablePush', () => {
  it('asks permission, subscribes with the API key and posts the subscription', async () => {
    install('default');
    expect(await enablePush()).toBe('subscribed');
    expect(requestPermission).toHaveBeenCalledOnce();
    expect(subscribe).toHaveBeenCalledOnce();
    const arg = subscribe.mock.calls[0]![0] as { userVisibleOnly: boolean; applicationServerKey: Uint8Array };
    expect(arg.userVisibleOnly).toBe(true);
    expect([...arg.applicationServerKey]).toEqual([...KEY_BYTES]);
    const post = calls.find((c) => c.method === 'POST')!;
    expect(post.path).toBe('/v1/push/subscriptions');
    expect(post.body).toEqual({
      endpoint: 'https://fcm.googleapis.com/fcm/send/new',
      keys: { p256dh: 'P', auth: 'A' },
      device_label: expect.stringMatching(/^.{1,64}$/),
      time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
  });

  it('does not ask again when permission is already granted', async () => {
    install('granted');
    expect(await enablePush()).toBe('subscribed');
    expect(requestPermission).not.toHaveBeenCalled();
  });

  it('answers denied, and touches nothing, when the browser says no', async () => {
    install('default');
    requestPermission.mockResolvedValue('denied');
    expect(await enablePush()).toBe('denied');
    expect(subscribe).not.toHaveBeenCalled();
    expect(calls).toEqual([]);
  });

  it('answers denied when the prompt is dismissed', async () => {
    install('default');
    requestPermission.mockResolvedValue('default');
    expect(await enablePush()).toBe('denied');
  });

  it('answers unsupported without Notification, a worker or the Push API', async () => {
    install('default');
    vi.stubGlobal('PushManager', undefined);
    expect(await enablePush()).toBe('unsupported');
    vi.unstubAllGlobals();
    expect(await enablePush()).toBe('unsupported');
  });

  it('answers failed when the key cannot be read', async () => {
    install('granted');
    routes['GET /v1/push/key'] = () => new Response('', { status: 500 });
    expect(await enablePush()).toBe('failed');
    expect(subscribe).not.toHaveBeenCalled();
  });

  it('answers failed, and drops the browser subscription, when the API refuses it', async () => {
    install('granted');
    const made = fakeSub('https://fcm.googleapis.com/fcm/send/new', KEY_BYTES);
    subscribe.mockResolvedValue(made);
    routes['POST /v1/push/subscriptions'] = () => Response.json({ error: 'endpoint_not_allowed' }, { status: 400 });
    expect(await enablePush()).toBe('failed');
    expect(made.unsubscribe).toHaveBeenCalled();
  });

  it('answers failed when subscribe throws or the network drops', async () => {
    install('granted');
    subscribe.mockRejectedValue(new Error('push service unavailable'));
    expect(await enablePush()).toBe('failed');
    install('granted');
    routes['POST /v1/push/subscriptions'] = () => {
      throw new TypeError('network');
    };
    expect(await enablePush()).toBe('failed');
  });

  it('replaces a subscription made with another key', async () => {
    install('granted');
    existing = fakeSub('https://fcm.googleapis.com/fcm/send/old', OTHER_BYTES);
    expect(await enablePush()).toBe('subscribed');
    expect(existing.unsubscribe).toHaveBeenCalled();
  });

  it('still subscribes when local storage is blocked', async () => {
    install('granted');
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    expect(await enablePush()).toBe('subscribed');
    vi.restoreAllMocks();
  });
});

describe('resubscribeIfStale', () => {
  const ENDPOINT = 'https://fcm.googleapis.com/fcm/send/old';

  it('leaves a subscription alone when the key matches', async () => {
    install('granted');
    existing = fakeSub(ENDPOINT, KEY_BYTES);
    expect(await resubscribeIfStale()).toBe(false);
    expect(existing.unsubscribe).not.toHaveBeenCalled();
    expect(subscribe).not.toHaveBeenCalled();
  });

  it('subscribes again with the new key when the key changed, without a prompt', async () => {
    install('granted');
    existing = fakeSub(ENDPOINT, OTHER_BYTES);
    expect(await resubscribeIfStale()).toBe(true);
    expect(existing.unsubscribe).toHaveBeenCalled();
    expect(subscribe).toHaveBeenCalledOnce();
    expect([...(subscribe.mock.calls[0]![0] as { applicationServerKey: Uint8Array }).applicationServerKey]).toEqual([...KEY_BYTES]);
    expect(requestPermission).not.toHaveBeenCalled();
    expect(calls.some((c) => c.method === 'POST')).toBe(true);
  });

  it('does not subscribe again when the row is missing from the list but the key matches', async () => {
    install('granted');
    routes['GET /v1/push/subscriptions'] = () => Response.json({ subscriptions: [] });
    existing = fakeSub(ENDPOINT, KEY_BYTES);
    await resubscribeIfStale();
    expect(existing.unsubscribe).not.toHaveBeenCalled();
    expect(subscribe).not.toHaveBeenCalled();
    expect(requestPermission).not.toHaveBeenCalled();
    expect(calls.some((c) => c.path === '/v1/push/subscriptions')).toBe(false);
  });

  it('does nothing without a granted permission or without a subscription', async () => {
    install('default');
    existing = fakeSub(ENDPOINT, OTHER_BYTES);
    expect(await resubscribeIfStale()).toBe(false);
    expect(calls).toEqual([]);
    resetPushSync();
    install('granted');
    existing = null;
    expect(await resubscribeIfStale()).toBe(false);
    expect(subscribe).not.toHaveBeenCalled();
    expect(requestPermission).not.toHaveBeenCalled();
  });

  it('leaves everything as it is when the API cannot be read', async () => {
    install('granted');
    existing = fakeSub(ENDPOINT, OTHER_BYTES);
    routes['GET /v1/push/key'] = () => new Response('', { status: 503 });
    expect(await resubscribeIfStale()).toBe(false);
    expect(existing.unsubscribe).not.toHaveBeenCalled();
    expect(subscribe).not.toHaveBeenCalled();
  });

  it('runs once per page load', async () => {
    install('granted');
    existing = fakeSub(ENDPOINT, KEY_BYTES);
    await resubscribeIfStale();
    expect(await resubscribeIfStale()).toBe(false);
    expect(calls.filter((c) => c.path === '/v1/push/key')).toHaveLength(1);
  });
});

describe('resubscribeIfStale registration result', () => {
  it('answers false when the new subscription is not registered', async () => {
    install('granted');
    existing = fakeSub('https://fcm.googleapis.com/fcm/send/old', OTHER_BYTES);
    routes['POST /v1/push/subscriptions'] = () => Response.json({ error: 'x' }, { status: 400 });
    expect(await resubscribeIfStale()).toBe(false);
  });
});

describe('this browser row id', () => {
  const STORE = 'dojo.push.this-browser';
  const NEW = 'https://fcm.googleapis.com/fcm/send/new';

  it('keeps the id the API answered with the endpoint it was made for', async () => {
    install('granted');
    await enablePush();
    expect(JSON.parse(localStorage.getItem(STORE)!)).toEqual({ id: 'row-1', endpoint: NEW });
  });

  it('answers the id only while the browser still holds that endpoint', async () => {
    install('granted');
    localStorage.setItem(STORE, JSON.stringify({ id: 'row-1', endpoint: NEW }));
    existing = fakeSub(NEW, KEY_BYTES);
    expect(await thisBrowserRowId()).toBe('row-1');
    existing = fakeSub('https://other.example/endpoint', KEY_BYTES);
    expect(await thisBrowserRowId()).toBeNull();
    existing = null;
    expect(await thisBrowserRowId()).toBeNull();
  });

  it('answers null with nothing stored or garbage stored', async () => {
    install('granted');
    existing = fakeSub(NEW, KEY_BYTES);
    expect(await thisBrowserRowId()).toBeNull();
    localStorage.setItem(STORE, '{nope');
    expect(await thisBrowserRowId()).toBeNull();
  });

  it('falls back to null when storage throws, and subscribing still works', async () => {
    install('granted');
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('blocked');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('blocked');
    });
    existing = fakeSub(NEW, KEY_BYTES);
    expect(await thisBrowserRowId()).toBeNull();
    expect(await enablePush()).toBe('subscribed');
    vi.restoreAllMocks();
  });

  it('clears the stored id when this browser unsubscribes', async () => {
    install('granted');
    localStorage.setItem(STORE, JSON.stringify({ id: 'row-1', endpoint: NEW }));
    existing = fakeSub(NEW, KEY_BYTES);
    await unsubscribeThisBrowser();
    expect(existing.unsubscribe).toHaveBeenCalledOnce();
    expect(localStorage.getItem(STORE)).toBeNull();
  });
});
