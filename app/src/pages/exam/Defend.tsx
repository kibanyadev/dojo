import { useEffect, useId, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ExamFrame } from '../../components/ExamFrame';
import { closeDefend, defendOpen, EXAM_CURRENT_KEY, EXAM_KEY, EXAM_MESSAGES, saveDefend, type ExamAttempt } from '../../lib/exam';
import { defendLeft, hhmm, minutesSeconds } from '../../lib/examClock';
import { ME_KEY } from '../../lib/me';
import { useAnswers, type Seed } from '../../lib/useAnswers';
import { Headline } from '../Today';

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg disabled:opacity-45';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border border-line bg-surface px-[18px] text-[15px] font-bold text-fg disabled:opacity-45';
const mono = 'font-mono text-xs text-muted';
const save = (code: string, body: string, keepalive: boolean) => saveDefend(Number(code), body, keepalive);

/** L6 defend (technical-design 3.13, R59): three feedback-only questions for 30 minutes after submit. */
export function Defend({ role, parts, attempt, receivedAt }: { role: string; parts: string[]; attempt: ExamAttempt; receivedAt: number }) {
  const client = useQueryClient();
  const defend = defendOpen(attempt)!;
  const [now, setNow] = useState(() => Date.now());
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const sending = useRef(false);
  const seed: Record<string, Seed> = {};
  defend.questions.forEach((_, i) => (seed[String(i + 1)] = { body: defend.answers[i] ?? '' }));
  const answers = useAnswers(seed, {
    paused: false,
    save,
    onStopped: () => void client.invalidateQueries({ queryKey: EXAM_KEY }),
    onSignedOut: () => client.setQueryData(ME_KEY, null),
  });
  const left = defendLeft(attempt, receivedAt, now);
  const over = left === 0;
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  // Past closes_at the sweeper closes defend within a pass: look again until the state moves on.
  useEffect(() => {
    if (!over) return;
    const t = setInterval(() => void client.invalidateQueries({ queryKey: EXAM_KEY }), 3000);
    return () => clearInterval(t);
  }, [over, client]);

  async function close(skipped: boolean) {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setProblem('');
    if (!skipped) {
      await answers.flushAll();
      if (answers.unsaved()) {
        sending.current = false;
        setBusy(false);
        return setProblem('Some answers are not saved yet. Wait until every box says Saved, then send again.');
      }
    }
    const result = await closeDefend(skipped);
    sending.current = false;
    setBusy(false);
    if (result.ok) {
      if (result.attempt) client.setQueryData(EXAM_CURRENT_KEY, result.attempt);
      return;
    }
    if (result.reason === 'signed_out') client.setQueryData(ME_KEY, null);
    else {
      if (result.reason !== 'rate_limited' && result.reason !== 'failed') void client.invalidateQueries({ queryKey: EXAM_KEY });
      setProblem(EXAM_MESSAGES[result.reason]);
    }
  }

  const locked = over || answers.stopped;
  const stamp = answers.lastSaved ? hhmm(answers.lastSaved) : '';
  return (
    <ExamFrame role={role} parts={parts} states={parts.map(() => 'done' as const)} clock="submitted" note={'step 2 of 2\ndefend your changes'} leave={false}>
      <div className="mx-auto flex w-full max-w-[760px] flex-col gap-5">
        <div className="flex flex-col gap-2">
          <span className="font-mono text-[13px] text-muted">{attempt.role_title} exam · step 2 of 2</span>
          <Headline text="Defend the why." />
        </div>
        <p className="m-0 text-sm leading-[1.55] text-fg2">
          Three questions about your own changes. We read your exam server as text and ask why, the way a lead would in a review. Short answers in your own words are best. These are feedback only: they are not scored.
        </p>
        <p role="timer" aria-label="Time left to answer" className={mono}>
          {over ? 'The time to answer is over.' : `${minutesSeconds(left ?? 0)} left to answer. You can also skip.`}
        </p>
        <p role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
          {problem}
        </p>
        {defend.questions.map((q, i) => (
          <Question key={i} n={i + 1} of={defend.questions.length} question={q} answers={answers} readOnly={locked} />
        ))}
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-col gap-1">
            <span className={mono}>{stamp ? `draft saved ${stamp}` : 'drafts save as you type'} · no hints, no AI</span>
            <span className="text-[13px] text-muted">You can't edit your answers after sending.</span>
          </div>
          <div className="flex flex-col gap-2.5 md:flex-row">
            <button type="button" disabled={busy || locked} onClick={() => void close(true)} className={ghostBtn}>
              Skip, send no answers
            </button>
            <button type="button" disabled={busy || locked} onClick={() => void close(false)} className={primaryBtn}>
              Send answers
            </button>
          </div>
        </div>
      </div>
    </ExamFrame>
  );
}

function Question({ n, of, question, answers, readOnly }: { n: number; of: number; question: string; answers: ReturnType<typeof useAnswers>; readOnly: boolean }) {
  const id = useId();
  const code = String(n);
  const state = answers.state(code);
  const at = answers.savedAt(code);
  const filled = answers.value(code).trim() !== '';
  const status = state === 'saving' ? 'Saving...' : state === 'rejected' ? 'This box cannot be saved. Reload the page.' : state === 'failed' ? 'Not saved yet. Trying again.' : at ? `Saved ${hhmm(at)}` : 'Saves as you type';
  return (
    <div className={card}>
      <div className="flex items-center justify-between">
        <span className="font-mono text-xs text-accentink">
          question {n} of {of}
        </span>
        <span className={`inline-flex h-[26px] items-center rounded-md px-2.5 text-xs font-bold ${filled ? 'bg-oksoft text-ok' : 'bg-surface2 text-muted'}`}>{filled ? 'answered' : 'to answer'}</span>
      </div>
      <label htmlFor={id} className="text-base leading-[1.4] font-extrabold">
        {question}
      </label>
      <textarea
        id={id}
        rows={3}
        maxLength={2000}
        readOnly={readOnly}
        value={answers.value(code)}
        onChange={(e) => answers.change(code, e.target.value)}
        onBlur={() => void answers.flush(code)}
        className="min-h-20 w-full resize-y rounded-[10px] border border-line bg-bg p-3 text-sm leading-normal text-fg read-only:bg-surface2"
      />
      <span role="status" className={`${mono} ${state === 'failed' || state === 'rejected' ? '!text-bad' : ''}`}>
        {status}
      </span>
    </div>
  );
}

/** L6 defend while the questions are still being written from the diff (3.14, R81): the 30 minutes start when they appear. */
export function DefendPreparing({ role, parts, attempt }: { role: string; parts: string[]; attempt: ExamAttempt }) {
  return (
    <ExamFrame role={role} parts={parts} states={parts.map(() => 'done' as const)} clock="submitted" note={'step 2 of 2\ndefend your changes'} leave={false}>
      <div className="mx-auto flex w-full max-w-[760px] flex-col gap-5">
        <div className="flex flex-col gap-2">
          <span className="font-mono text-[13px] text-muted">{attempt.role_title} exam · step 2 of 2</span>
          <Headline text="Defend the why." />
        </div>
        <div className={card}>
          <p role="status" className="m-0 text-base font-extrabold">
            Preparing your questions.
          </p>
          <p className="m-0 text-sm leading-[1.55] text-fg2">We are reading what you changed to write them. Your 30 minutes to answer start when they appear. You do not need to do anything.</p>
        </div>
      </div>
    </ExamFrame>
  );
}
