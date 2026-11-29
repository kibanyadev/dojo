// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { isFirstVisit, makeRiseDetector, markNotifyAsked, notifyAsked, resetVisit, shouldAskNotify, type AskInputs } from './notifyAsk';

const ok: AskInputs = { visible: true, firstVisit: false, asked: false, supported: true, permission: 'default' };

describe('shouldAskNotify', () => {
  it('asks a returning learner whose browser has not decided', () => {
    expect(shouldAskNotify(ok)).toBe(true);
  });
  it.each([
    ['hidden app', { visible: false }],
    ['first visit', { firstVisit: true }],
    ['already asked', { asked: true }],
    ['no push support', { supported: false }],
    ['permission granted', { permission: 'granted' as const }],
    ['permission denied', { permission: 'denied' as const }],
  ])('never asks: %s', (_name, change) => {
    expect(shouldAskNotify({ ...ok, ...change })).toBe(false);
  });
});

describe('makeRiseDetector', () => {
  it('fires when check_count goes up from an earlier event', () => {
    const rose = makeRiseDetector();
    expect(rose('a', 1, null)).toBe(false);
    expect(rose('a', 1, null)).toBe(false);
    expect(rose('a', 2, null)).toBe(true);
  });
  it('compares a ticket first seen against its cached count', () => {
    const rose = makeRiseDetector();
    expect(rose('a', 3, 2)).toBe(true);
    expect(makeRiseDetector()('a', 3, 3)).toBe(false);
  });
  it('tracks tickets apart and ignores a null count', () => {
    const rose = makeRiseDetector();
    rose('a', 5, null);
    expect(rose('b', 1, null)).toBe(false);
    expect(rose('a', null, null)).toBe(false);
  });
});

describe('visits and the asked flag', () => {
  beforeEach(() => {
    localStorage.clear();
    resetVisit();
  });
  it('the first page load is a first visit, for its whole life; the next load is not', () => {
    expect(isFirstVisit()).toBe(true);
    expect(isFirstVisit()).toBe(true);
    resetVisit();
    expect(isFirstVisit()).toBe(false);
  });
  it('remembers being asked', () => {
    expect(notifyAsked()).toBe(false);
    markNotifyAsked();
    expect(notifyAsked()).toBe(true);
  });
  it('with blocked storage every load looks like a first visit, so it never asks', () => {
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new DOMException('blocked', 'SecurityError');
    });
    expect(isFirstVisit()).toBe(true);
    resetVisit();
    expect(isFirstVisit()).toBe(true);
    vi.restoreAllMocks();
  });
});
