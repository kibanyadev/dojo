import { describe, expect, it } from 'vitest';
import type { ExamAttempt, ExamClock } from './exam';
import { examLeft, hoursMinutes, minutesSeconds, pauseLeft, warningFor } from './examClock';

const clock = (over: Partial<ExamClock> = {}): ExamClock => ({ started_at: '2026-12-05T09:00:00Z', deadline: '2026-12-05T12:00:00Z', paused_at: null, pause_used: false, pause_s: 900, pause_ends_at: null, ...over });
const attempt = (over: Partial<ExamAttempt> = {}) => ({ id: 'a', state: 'running', server_now: '2026-12-05T11:00:00Z', clock: clock(), ...over }) as ExamAttempt;

describe('examLeft', () => {
  it('counts from the server time, not the client clock', () => {
    expect(examLeft(attempt(), 1_000_000, 1_000_000)).toBe(3600);
    expect(examLeft(attempt(), 1_000_000, 1_030_000)).toBe(3570);
  });
  it('freezes at paused_at while paused', () => {
    const a = attempt({ state: 'paused', clock: clock({ paused_at: '2026-12-05T10:30:00Z', pause_ends_at: '2026-12-05T10:45:00Z' }) });
    expect(examLeft(a, 0, 0)).toBe(5400);
    expect(examLeft(a, 0, 600_000)).toBe(5400);
  });
  it('never goes below zero and is null without a deadline', () => {
    expect(examLeft(attempt({ server_now: '2026-12-05T13:00:00Z' }), 0, 0)).toBe(0);
    expect(examLeft(attempt({ clock: clock({ deadline: null }) }), 0, 0)).toBeNull();
  });
});

describe('pauseLeft', () => {
  it('counts to pause_ends_at', () => {
    const a = attempt({ server_now: '2026-12-05T10:33:40Z', clock: clock({ paused_at: '2026-12-05T10:30:00Z', pause_ends_at: '2026-12-05T10:45:00Z' }) });
    expect(minutesSeconds(pauseLeft(a, 0, 0) ?? 0)).toBe('11:20');
  });
});

describe('warningFor', () => {
  it('names the most urgent threshold crossed', () => {
    expect([3600, 1800, 1200, 600, 599, 300, 1, 0].map(warningFor)).toEqual([null, 30, 30, 10, 10, 5, 5, null]);
  });
});

it('formats extra time as hours and minutes', () => {
  expect(hoursMinutes(16200)).toBe('4:30');
});
