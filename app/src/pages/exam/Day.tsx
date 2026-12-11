import { Suspense, useEffect, useId, useRef, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Navigate, useNavigate, useParams } from 'react-router';
import { ExamDialog } from '../../components/ExamDialog';
import { ExamFrame, ExamMark, type PartState } from '../../components/ExamFrame';
import { LazyTerminal } from '../../components/LazyTerminal';
import { Mentor } from '../../components/Mentor';
import { clockText, EXAM_ANSWER_MAX_BYTES, EXAM_CURRENT_KEY, EXAM_KEY, EXAM_MESSAGES, examNotStarted, LOST_MESSAGE, pauseAttempt, resumeAttempt, submitAttempt, useExam, type ExamAttempt, type ExamPart, type ExamResult } from '../../lib/exam';
import { examLeft, hhmm, hoursMinutes, minutesSeconds, pauseLeft, warningFor } from '../../lib/examClock';
import { ME_KEY } from '../../lib/me';
import { useMobile } from '../../lib/phone';
import { READ_MESSAGES, ReadError } from '../../lib/read';
import { readStored, writeStored } from '../../lib/storage';
import { EXAM_TERMINAL_PATH } from '../../lib/terminalLink';
import { useAnswers, type Seed } from '../../lib/useAnswers';
import { Headline } from '../Today';

const HIDE_KEY = 'dojo.exam.hideClock';
const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border border-line bg-surface px-[18px] text-[15px] font-bold text-fg disabled:opacity-45';
const headBtn = 'inline-flex h-11 items-center rounded-[10px] border border-line bg-surface px-3 text-[13px] font-bold text-fg disabled:opacity-45 md:h-[34px]';

const rubrics = (part: ExamPart) => part.items.filter((i) => i.kind === 'rubric');
const mono = 'font-mono text-xs text-muted';

function Answer({ code, title, answers, readOnly }: { code: string; title: string; answers: ReturnType<typeof useAnswers>; readOnly: boolean }) {
  const id = useId();
  const at = answers.savedAt(code);
  const state = answers.state(code);
  const long = answers.tooLong(code);
  const status = long ? 'This answer is too long to save. Shorten it.' : state === 'saving' ? 'Saving...' : state === 'rejected' ? 'This box cannot be saved. Reload the page.' : state === 'failed' ? 'Not saved yet. Trying again.' : at ? `Saved ${hhmm(at)}` : 'Saves as you type';
  return (
    <div className={card}>
      <label htmlFor={id} className="text-base font-extrabold">
        {title}
      </label>
      <textarea
        id={id}
        rows={8}
        maxLength={20000}
        readOnly={readOnly}
        value={answers.value(code)}
        onChange={(e) => answers.change(code, e.target.value)}
        onBlur={() => void answers.flush(code)}
        className="w-full resize-y rounded-[10px] border border-line bg-bg p-3 text-[15px] leading-[1.55] text-fg read-only:bg-surface2"
      />
      <span role="status" className={`${mono} ${long || state === 'failed' || state === 'rejected' ? '!text-bad' : ''}`}>
        {status}
      </span>
    </div>
  );
}

/** The warnings at 30, 10 and 5 minutes: a text banner the learner can dismiss, with the earlier ones listed below it. */
function Warnings({ seen, current, onRead }: { seen: Record<number, { at: string; read: boolean }>; current: number | null; onRead: (m: number) => void }) {
  const earlier = Object.entries(seen)
    .filter(([m]) => Number(m) !== current)
    .sort(([a], [b]) => Number(b) - Number(a));
  const open = current !== null && !seen[current]?.read;
  if (!open) return null;
  return (
    <div role="status" className="flex items-start gap-3 rounded-[14px] border-2 border-[#8A5A00] bg-[#FBF1DA] p-4 text-fg">
      <span aria-hidden="true" className="inline-flex size-6 flex-none items-center justify-center rounded-full bg-[#8A5A00] font-extrabold text-white">
        !
      </span>
      <div className="flex flex-1 flex-col gap-1">
        <div className="text-base font-extrabold">{current} minutes left</div>
        <div className="text-sm leading-normal">Finish the part you are on, then submit. Your work is autosaved, and the fixes are checked after a reboot when you submit.</div>
        {earlier.length > 0 && (
          <div className={mono}>
            Earlier: {earlier.map(([m, w]) => `${m} minutes left, ${w.at}${w.read ? ' (read)' : ''}`).join('; ')}
          </div>
        )}
      </div>
      <button type="button" onClick={() => onRead(current)} className={ghostBtn}>
        Dismiss
      </button>
    </div>
  );
}

// Before the clock (3.13: no `parts` while `preparing`) the day is the terminal alone.
const START_PART: ExamPart = { code: 'start', title: 'Your work day', from: null, body: '', items: [] };

function Day({ role, attempt, receivedAt, extra, titles, fullClock }: { role: string; attempt: ExamAttempt; receivedAt: number; extra: string; titles: string[]; fullClock: string }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const [now, setNow] = useState(() => Date.now());
  const [kept, setKept] = useState<ExamPart[]>(attempt.parts ?? []);
  const [picked, setPicked] = useState<string | null>(null);
  const [first, setFirst] = useState<string | null>(null);
  const [seen, setSeen] = useState<Record<number, { at: string; read: boolean }>>({});
  const [hidden, setHidden] = useState(() => readStored(HIDE_KEY) === '1');
  const [leaving, setLeaving] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [lost, setLost] = useState(false);
  const [unsaved, setUnsaved] = useState(false);
  const phone = useMobile();
  const submitBtn = useRef<HTMLButtonElement>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const sending = useRef(false);
  const paused = attempt.state === 'paused';
  const starting = attempt.state === 'preparing';
  // A paused attempt carries no parts (3.13): keep the last ones so the page stays as the learner left it.
  if (attempt.parts && attempt.parts !== kept) setKept(attempt.parts);
  const parts = attempt.parts ?? kept;

  const left = examLeft(attempt, receivedAt, now);
  const expired = !paused && left === 0;
  const warn = !paused && left !== null ? warningFor(left) : null;
  // A pause or the deadline ends the choice to submit: close the confirm so it cannot send over them.
  if ((paused || expired) && confirming) setConfirming(false);
  if (warn !== null && !seen[warn]) setSeen({ ...seen, [warn]: { at: hhmm(now), read: false } });

  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  // Past the deadline the sweeper submits within 15 s: look again until the state moves on.
  useEffect(() => {
    if (!expired) return;
    const t = setInterval(() => void client.invalidateQueries({ queryKey: EXAM_KEY }), 3000);
    return () => clearInterval(t);
  }, [expired, client]);

  const seed: Record<string, Seed> = {};
  parts.forEach((p) => rubrics(p).forEach((i) => (seed[i.code] = { body: i.body ?? '', saved_at: i.saved_at })));
  const answers = useAnswers(seed, {
    paused,
    onStopped: () => void client.invalidateQueries({ queryKey: EXAM_KEY }),
    onSignedOut: () => client.setQueryData(ME_KEY, null),
    maxBytes: EXAM_ANSWER_MAX_BYTES,
  });
  const locked = paused || expired || answers.stopped || lost;

  const partDone = (p: ExamPart) => rubrics(p).length > 0 && rubrics(p).every((i) => answers.value(i.code).trim() !== '');
  // The default part is chosen once, when the parts first arrive; autosave must never move the open part.
  const fallback = parts.find((p) => !partDone(p))?.code ?? parts[0]?.code;
  if (first === null && fallback !== undefined) setFirst(fallback);
  const open = picked ?? first ?? fallback;
  const part = starting ? START_PART : parts.find((p) => p.code === open);
  const machine = part?.items.find((i) => i.kind === 'machine');
  const states: PartState[] = parts.map((p) => (partDone(p) ? 'done' : p.code === open ? 'current' : 'todo'));

  async function change(call: () => Promise<ExamResult>, then?: () => void) {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setProblem('');
    const result = await call();
    sending.current = false;
    setBusy(false);
    if (result.ok) {
      if (result.attempt) client.setQueryData(EXAM_CURRENT_KEY, result.attempt);
      then?.();
      return;
    }
    if (result.reason === 'signed_out') client.setQueryData(ME_KEY, null);
    else if (result.reason === 'exam_machine_lost') setLost(true);
    else {
      if (result.reason !== 'rate_limited' && result.reason !== 'failed') void client.invalidateQueries({ queryKey: EXAM_KEY });
      setProblem(EXAM_MESSAGES[result.reason]);
    }
  }
  async function send() {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    await answers.flushAll();
    sending.current = false;
    setBusy(false);
    if (answers.unsaved()) return setUnsaved(true);
    setUnsaved(false);
    setConfirming(false);
    void change(submitAttempt, () => void navigate(`/exam/${role}/result`));
  }
  const toggleClock = (hide: boolean) => {
    setHidden(hide);
    writeStored(HIDE_KEY, hide ? '1' : '0');
  };

  const pauseOn = !starting && !paused && !attempt.clock?.pause_used && (attempt.clock?.pause_s ?? 0) > 0;
  const clockSlot = starting ? undefined : paused ? (
    <span className="inline-flex h-[34px] items-center gap-2 rounded-[10px] bg-surface2 px-3 font-mono text-[15px] font-bold">
      <svg width="12" height="12" viewBox="0 0 12 12" aria-hidden="true">
        <rect x="2" y="1" width="3" height="10" fill="currentColor" />
        <rect x="7" y="1" width="3" height="10" fill="currentColor" />
      </svg>
      <span className="sr-only">Clock paused at </span>
      {clockText(left ?? 0)}
      <span className="text-xs font-semibold text-muted">paused</span>
    </span>
  ) : hidden ? (
    <>
      <span className="inline-flex h-[34px] items-center rounded-[10px] bg-surface2 px-3 font-mono text-[13px] font-bold">Clock hidden</span>
      <button type="button" onClick={() => toggleClock(false)} className={headBtn}>
        Show clock
      </button>
    </>
  ) : (
    <>
      <span role="timer" aria-label="Time left in your shift" className="inline-flex h-[34px] items-center gap-2 rounded-[10px] bg-surface2 px-3 font-mono text-[15px] font-bold">
        <span aria-hidden="true" className="size-2 rounded-full bg-bad" />
        {clockText(left ?? 0)}
      </span>
      <button type="button" onClick={() => toggleClock(true)} className="hidden min-h-11 bg-transparent px-1 text-[13px] font-bold text-fg2 underline md:inline">
        Hide clock
      </button>
    </>
  );
  const actions = (
    <>
      {extra && <span className="hidden h-[26px] items-center rounded-md bg-accentsoft px-2 font-mono text-xs font-bold whitespace-nowrap text-accentink md:inline-flex">Extra time on · {extra}</span>}
      {paused && (
        <button type="button" disabled={busy} onClick={() => void change(resumeAttempt)} className={`${headBtn} !border-0 !bg-accent !text-accentfg`}>
          Resume
        </button>
      )}
      {pauseOn && (
        <button type="button" disabled={busy || locked} onClick={() => void change(() => answers.flushAll().then(pauseAttempt))} className={headBtn}>
          Pause · 1 left
        </button>
      )}
    </>
  );
  const stamp = answers.lastSaved ? hhmm(answers.lastSaved) : '';
  const autosaved = stamp ? `Your work is autosaved (${stamp}).` : 'Your work is autosaved.';
  const note = starting ? 'no hints · no AI\nclock not started' : `${paused ? 'pause used' : hidden ? 'warnings stay on' : 'no hints · no AI'}\n${stamp ? `Saved ${stamp}` : 'autosave on'}`;
  const pauseS = attempt.clock?.pause_s ?? 0;
  const message = part?.from ? `${part.from.name} · ${part.from.role}` : '';

  return (
    <ExamFrame role={role} parts={starting ? titles : parts.map((p) => p.title)} states={starting ? undefined : states} clock={starting ? fullClock : ''} clockSlot={clockSlot} actions={actions} note={note} onLeave={() => setLeaving(true)}>
      <p role="status" className="sr-only">
        {paused ? 'The exam is paused.' : starting ? '' : 'The clock is running.'}
      </p>
      <p role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
        {problem}
      </p>
      {expired && (
        <div role="status" className="rounded-[14px] border-2 border-[#8A5A00] bg-[#FBF1DA] p-4 text-sm leading-normal">
          <b className="text-base">Time is up.</b> What you autosaved is being submitted and graded as it stands.
        </div>
      )}
      <Warnings seen={seen} current={warn} onRead={(m) => setSeen({ ...seen, [m]: { at: seen[m]?.at ?? '', read: true } })} />
      {answers.stopped && !expired && !paused && (
        <p role="status" className="m-0 text-sm font-semibold text-bad">
          The exam is no longer running, so your answers cannot change. They stay as last saved.
        </p>
      )}
      {part ? (
        <>
          <div className="flex flex-col gap-2">
            {!starting && (
              <span className="font-mono text-[13px] text-muted">
                part {parts.indexOf(part) + 1} of {parts.length} · {part.title}
              </span>
            )}
            <Headline text={part.title} />
          </div>
          <div className="grid items-start gap-5 md:grid-cols-[1fr_380px] md:gap-6">
            <div className="flex min-w-0 flex-col gap-4">
              <div className={card}>
                {message && <b className="text-sm">{message}</b>}
                <p className="m-0 text-[15px] leading-[1.55] whitespace-pre-line">{part.body}</p>
              </div>
              {(starting || machine) && (
                <div className={card}>
                  <b className="text-base">{machine?.title ?? 'Your work machine'}</b>
                  {phone ? (
                    <p className="m-0 text-sm leading-[1.55] text-fg2">
                      {starting ? 'The work day needs a computer. Open this page on one. Your clock has not started.' : 'The terminal needs a keyboard. Your clock is running. Open this page on a computer to work on the machine.'}
                    </p>
                  ) : (
                    <>
                      {!locked && (
                        <Suspense fallback={<p role="status" className="m-0 text-muted">Loading the terminal...</p>}>
                          <LazyTerminal
                            path={EXAM_TERMINAL_PATH}
                            label="Exam machine, no internet"
                            onLeave={() => submitBtn.current?.focus()}
                            onStatus={(s) => s.kind === 'ended' && void client.invalidateQueries({ queryKey: EXAM_KEY })}
                          />
                        </Suspense>
                      )}
                      <p className="m-0 text-[13px] leading-[1.55] text-muted">
                        {starting ? 'Connecting starts the clock. ' : 'Fixes are checked when you submit, not while you work. '}Prefer your own terminal? <code className="font-mono text-xs">dojo exam</code> connects to this same machine.
                      </p>
                    </>
                  )}
                </div>
              )}
              {part.items.map((item) => item.kind === 'rubric' && <Answer key={item.code} code={item.code} title={item.title} answers={answers} readOnly={locked} />)}
            </div>
            {!starting && (
            <div className="flex flex-col gap-4">
              <div className={card}>
                <div className="flex items-center justify-between">
                  <div className="text-base font-extrabold">Your day</div>
                  <span className={mono}>
                    {states.filter((s) => s === 'done').length} of {parts.length} done
                  </span>
                </div>
                {parts.map((p, i) => (
                  <button
                    key={p.code}
                    type="button"
                    aria-current={p.code === open ? 'step' : undefined}
                    onClick={() => setPicked(p.code)}
                    className={`flex min-h-11 items-center gap-3 rounded-xl border px-3.5 py-2 text-left text-sm ${p.code === open ? 'border-accent bg-accentsoft font-bold' : 'border-line bg-surface font-medium'}`}
                  >
                    <span aria-hidden="true" className={`size-2.5 flex-none rounded-full ${states[i] === 'done' ? 'bg-ok' : p.code === open ? 'bg-accent' : 'bg-muted'}`} />
                    <span className="min-w-0 flex-1 truncate">{p.title}</span>
                    <span className={mono}>{states[i] === 'done' ? 'done' : p.code === open ? 'working' : 'to do'}</span>
                  </button>
                ))}
              </div>
              <div className={card}>
                <div className="text-base font-extrabold">Done?</div>
                <p className="m-0 text-sm leading-[1.55] text-fg2">Submit when you are happy with every part. You will see a summary first. Nothing can change after you confirm.</p>
                <button ref={submitBtn} type="button" disabled={busy || locked} onClick={() => { setUnsaved(false); setConfirming(true); }} className={primaryBtn}>
                  Submit the exam
                </button>
              </div>
              <div className={card}>
                <div className="text-base font-extrabold">Exam rules</div>
                <p className="m-0 text-sm leading-[1.45]">man pages and the Dojo docs are allowed.</p>
                <p className="m-0 text-sm leading-[1.45]">No hints, no AI, no internet.</p>
                <p className="m-0 text-sm leading-[1.45]">Every fix is checked after a reboot, when you submit.</p>
              </div>
              <Mentor>Write for someone who was not here.</Mentor>
            </div>
            )}
          </div>
        </>
      ) : (
        <p className="m-0 text-muted">{paused ? 'Resume to see your work day.' : 'Loading your work day...'}</p>
      )}
      {paused && (
        <ExamDialog title="Exam paused" modal={false}>
          <p className="m-0 text-sm leading-[1.55] text-fg2">
            The clock is stopped at <b>{clockText(left ?? 0)}</b>. You used your one pause: you have <b>{minutesSeconds(pauseLeft(attempt, receivedAt, now) ?? 0)}</b> of its {minutesSeconds(pauseS)} left, then the clock restarts on its own.
          </p>
          <p className="m-0 text-sm leading-[1.55] text-fg2">{autosaved} The machine stays as you left it. Typing is off until you resume.</p>
          <p className={mono}>No hints · no AI while paused</p>
          <div>
            <button type="button" disabled={busy} onClick={() => void change(resumeAttempt)} className={primaryBtn}>
              Resume the exam
            </button>
          </div>
        </ExamDialog>
      )}
      {confirming && !lost && (
        <ExamDialog title="Submit the exam?" onClose={() => setConfirming(false)}>
          <p className="m-0 text-sm leading-[1.55] text-fg2">
            Check this before you send it. <b>You cannot change anything after you confirm.</b>
          </p>
          <ul className="m-0 flex list-none flex-col gap-2 p-0">
            {parts.map((p, i) => (
              <li key={p.code} className="flex items-start gap-2.5 text-sm leading-[1.45]">
                <ExamMark state={rubrics(p).length === 0 ? 'waiting' : partDone(p) ? 'ok' : 'warn'} />
                <span>
                  {p.title} · {rubrics(p).length === 0 ? 'checked on the machine' : states[i] === 'done' ? 'answered' : 'you have not started it'}
                </span>
              </li>
            ))}
          </ul>
          {(unsaved || parts.some((p) => rubrics(p).some((r) => answers.state(r.code) === 'failed' || answers.state(r.code) === 'rejected'))) && (
            <p role="alert" className="m-0 text-sm font-semibold text-bad">
              Some answers are not saved yet. Wait until every box says Saved, or reload the page if a box asks you to, then submit again.
            </p>
          )}
          <p className="m-0 text-[13px] leading-[1.55] text-muted">
            <b>What happens next:</b> the fixes on the machine are checked after you submit, after a reboot (about 5 minutes). Then three why-questions, feedback only. A Not yet arrives by email right after the why-questions. A pass is checked by a person first, usually within one working day.
          </p>
          <div className="flex flex-col gap-2.5 md:flex-row">
            <button
              type="button"
              disabled={busy}
              onClick={() => void send()}
              className={primaryBtn}
            >
              Submit the exam
            </button>
            <button type="button" data-autofocus onClick={() => setConfirming(false)} className={ghostBtn}>
              Cancel, keep working
            </button>
          </div>
        </ExamDialog>
      )}
      {lost && (
        <ExamDialog title="Your exam machine stopped working" modal>
          <p className="m-0 text-sm leading-[1.55] text-fg2">{LOST_MESSAGE}</p>
          <div>
            <button
              type="button"
              onClick={() => {
                client.setQueryData(EXAM_CURRENT_KEY, null);
                void client.invalidateQueries({ queryKey: EXAM_KEY });
                void navigate(`/exam/${role}`);
              }}
              className={primaryBtn}
            >
              Start again
            </button>
          </div>
        </ExamDialog>
      )}
      {leaving && (
        <ExamDialog title="Leave the exam?" onClose={() => setLeaving(false)}>
          <p className="m-0 text-sm leading-[1.55] text-fg2">
            <b>Your attempt counts.</b> The clock keeps running while you are away, and your work is autosaved{stamp ? ` (${stamp})` : ''}.
          </p>
          <p className="m-0 text-sm leading-[1.55] text-fg2">You can come back until the clock reaches zero. If you do not, what you have is submitted when the time ends and graded as it stands.</p>
          {pauseOn && <p className="m-0 text-[13px] leading-[1.55] text-muted">To stop the clock for a while, use your one pause instead.</p>}
          <div className="flex flex-wrap gap-2.5">
            <button type="button" onClick={() => setLeaving(false)} className={primaryBtn}>
              Stay in the exam
            </button>
            <button
              type="button"
              onClick={() => {
                answers.flushAll();
                void navigate('/today');
              }}
              className={ghostBtn}
            >
              Leave, the clock keeps running
            </button>
          </div>
        </ExamDialog>
      )}
    </ExamFrame>
  );
}

/** R3/H2 (technical-design 2.7, 3.13): `/exam/:role/day`, the work day of a running or paused attempt. */
export function DayPage() {
  const { role = '' } = useParams();
  const client = useQueryClient();
  const { rules, current, attempt } = useExam(role);
  const signedOut = current.error instanceof ReadError && current.error.reason === 'signed_out';
  useEffect(() => {
    if (signedOut) client.setQueryData(ME_KEY, null);
  }, [signedOut, client]);

  const frame = (body: ReactNode) => (
    <ExamFrame role={role} parts={(rules.data?.parts ?? []).map((p) => p.title)} clock="" clockSlot={<span />} note="">
      {body}
    </ExamFrame>
  );
  if (current.isPending) return frame(<p role="status" className="m-0 text-muted">Loading...</p>);
  if (current.isError) {
    const reason = current.error instanceof ReadError ? current.error.reason : 'failed';
    return frame(
      <div role="alert" className="flex flex-col items-start gap-3">
        <p className="m-0 text-bad">{READ_MESSAGES[reason]}</p>
        <button type="button" onClick={() => void current.refetch()} className={ghostBtn}>
          Retry
        </button>
      </div>,
    );
  }
  if (attempt?.state === 'preparing' && !examNotStarted(attempt)) return <Navigate to={`/exam/${role}/machine`} replace />;
  if (attempt && ['submitted', 'grade_pending', 'published', 'appealed', 'voided', 'lost'].includes(attempt.state)) return <Navigate to={`/exam/${role}/result`} replace />;
  if (!attempt || (attempt.state !== 'running' && attempt.state !== 'paused' && attempt.state !== 'preparing')) return <Navigate to={`/exam/${role}`} replace />;
  const extra = attempt.time_factor > 1 && rules.data ? hoursMinutes(rules.data.duration_s * attempt.time_factor) : '';
  return <Day key={attempt.id} role={role} attempt={attempt} receivedAt={current.dataUpdatedAt} extra={extra} titles={(rules.data?.parts ?? []).map((p) => p.title)} fullClock={clockText(rules.data ? rules.data.duration_s * attempt.time_factor : 0)} />;
}
