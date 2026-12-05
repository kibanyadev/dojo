import { describe, expect, it } from 'vitest';
import { clockText, countWord, durationText, reasonText } from './exam';

describe('exam text helpers', () => {
  it('writes the exam length', () => {
    expect(durationText(10800)).toBe('3 hours');
    expect(durationText(3600)).toBe('1 hour');
    expect(durationText(16200)).toBe('4 h 30 min');
  });

  it('writes the clock before it starts', () => {
    expect(clockText(10800)).toBe('3:00:00');
    expect(clockText(16200)).toBe('4:30:00');
    expect(clockText(0)).toBe('0:00:00');
  });

  it('spells small counts', () => {
    expect([countWord(4), countWord(5), countWord(12)]).toEqual(['Four', 'Five', '12']);
  });

  it('puts each unmet rule in words, with the page that helps', () => {
    expect(reasonText({ code: 'tickets_left', count: 3 }, 'Support L1')).toMatchObject({ text: '3 tickets are left before the exam.', to: '/path' });
    expect(reasonText({ code: 'tickets_left', count: 1 }, 'Support L1').text).toBe('1 ticket is left before the exam.');
    expect(reasonText({ code: 'retry_wait', retry_after: '2027-02-21T10:00:00Z' }, 'Support L1').text).toBe('You can try again on 21 February.');
    expect(reasonText({ code: 'open_attempt', role: 'systems-l2' }, 'Support L1').to).toBe('/exam/systems-l2');
    expect(reasonText({ code: 'passed' }, 'Support L1').text).toBe('You have already passed Support L1.');
    expect(reasonText({ code: 'whatever' }, 'Support L1').text).toContain('not met');
  });
});
