import { describe, expect, it } from 'vitest';
import { canTestOut, nameProblem } from './record';

describe('nameProblem (R69)', () => {
  it.each(['Irene Martín', 'a', 'x'.repeat(40), '  padded  ', 'नमस्ते', 'a‍b'])('accepts %j', (v) => expect(nameProblem(v)).toBeNull());
  it('counts characters after trimming and normalizing', () => {
    expect(nameProblem(`${'x'.repeat(40)}  `)).toBeNull();
    expect(nameProblem('x'.repeat(41))).toBe('too_long');
    expect(nameProblem('😀'.repeat(40))).toBeNull();
    expect(nameProblem('😀'.repeat(41))).toBe('too_long');
  });
  it('rejects line breaks and separators', () => {
    for (const c of ['\n', '\r', '\u0085', ' ', ' ']) expect(nameProblem(`a${c}b`)).toBe('line_break');
  });
  it('rejects control and bidi characters but not ZWNJ or ZWJ', () => {
    for (const c of ['\u0000', '\u0007', '‮', '⁦', '​', '﻿']) expect(nameProblem(`a${c}b`)).toBe('control_character');
    expect(nameProblem('a‌b')).toBeNull();
  });
  it('treats a blank name as fine (it clears)', () => expect(nameProblem('   ')).toBeNull());
});

describe('canTestOut', () => {
  it('needs the exam to allow it and the role not to be passed', () => {
    expect(canTestOut({ role: 'support-l1', test_out_allowed: true, passed: false })).toBe(true);
    expect(canTestOut({ role: 'support-l1', test_out_allowed: true, passed: true })).toBe(false);
    expect(canTestOut({ role: 'soc-l1', test_out_allowed: false, passed: false })).toBe(false);
    expect(canTestOut(undefined)).toBe(false);
  });
});
