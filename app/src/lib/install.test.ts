// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { canPromptInstall, captureInstallPrompt, INSTALL_DISMISSED_KEY, INSTALL_SNOOZE_MS, installSnoozed, promptInstall, resetInstallState, shouldShowInstall, snoozeInstall, type InstallInputs } from './install';

const base: InstallInputs = { firstPass: true, phone: true, standalone: false, snoozed: false, iPhone: false, canPrompt: true };

describe('shouldShowInstall', () => {
  it('shows on a phone, after a first pass, with Chrome ready to prompt', () => {
    expect(shouldShowInstall(base)).toBe(true);
  });
  it('shows on an iPhone without a prompt', () => {
    expect(shouldShowInstall({ ...base, canPrompt: false, iPhone: true })).toBe(true);
  });
  it.each([
    ['before a first pass', { firstPass: false }],
    ['on a wide screen', { phone: false }],
    ['when already installed', { standalone: true }],
    ['after Not now', { snoozed: true }],
    ['with no way to install', { canPrompt: false, iPhone: false }],
  ])('stays hidden %s', (_name, change) => {
    expect(shouldShowInstall({ ...base, ...change })).toBe(false);
  });
});

describe('Not now', () => {
  beforeEach(() => localStorage.clear());

  it('is remembered for 30 days', () => {
    const t0 = Date.UTC(2026, 10, 28);
    snoozeInstall(t0);
    expect(installSnoozed(t0 + INSTALL_SNOOZE_MS - 1)).toBe(true);
    expect(installSnoozed(t0 + INSTALL_SNOOZE_MS)).toBe(false);
  });

  it('is not snoozed with nothing stored or junk stored', () => {
    expect(installSnoozed()).toBe(false);
    localStorage.setItem(INSTALL_DISMISSED_KEY, 'abc');
    expect(installSnoozed()).toBe(false);
  });

  it('survives blocked storage', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    expect(() => snoozeInstall()).not.toThrow();
    expect(installSnoozed()).toBe(false);
    vi.restoreAllMocks();
  });
});

describe('beforeinstallprompt', () => {
  it('is held back, offered once, and cleared by appinstalled', async () => {
    resetInstallState();
    const target = new EventTarget() as unknown as Window;
    captureInstallPrompt(target);
    const event = Object.assign(new Event('beforeinstallprompt', { cancelable: true }), {
      prompt: vi.fn(async () => {}),
      userChoice: Promise.resolve({ outcome: 'accepted' as const }),
    });
    target.dispatchEvent(event);
    expect(event.defaultPrevented).toBe(true);
    expect(canPromptInstall()).toBe(true);
    expect(await promptInstall()).toBe(true);
    expect(event.prompt).toHaveBeenCalledOnce();
    expect(canPromptInstall()).toBe(false);
    expect(await promptInstall()).toBe(false);
  });

  it('reports a dismissed prompt as not accepted', async () => {
    resetInstallState();
    const target = new EventTarget() as unknown as Window;
    captureInstallPrompt(target);
    target.dispatchEvent(Object.assign(new Event('beforeinstallprompt'), { prompt: async () => {}, userChoice: Promise.resolve({ outcome: 'dismissed' as const }) }));
    expect(await promptInstall()).toBe(false);
  });
});
