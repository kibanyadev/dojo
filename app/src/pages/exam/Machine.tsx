import { useEffect, useRef, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useNavigate, useParams } from 'react-router';
import { ExamFrame } from '../../components/ExamFrame';
import { Mentor } from '../../components/Mentor';
import { cancelAttempt, clockText, EXAM_CURRENT_KEY, EXAM_KEY, EXAM_MESSAGES, useExam } from '../../lib/exam';
import { ME_KEY, useMe } from '../../lib/me';
import { useMobile } from '../../lib/phone';
import { READ_MESSAGES, ReadError } from '../../lib/read';
import { CliMirror, Steps, Why } from '../Lab';
import { Headline } from '../Today';

const card = 'flex flex-col gap-4 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg no-underline';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border border-ctl bg-surface px-4 text-[15px] font-bold text-fg no-underline disabled:opacity-45';

/** H1 for the exam (technical-design 3.13): `/exam/:role/machine`, the lab's steps and CLI mirror around an exam machine. */
export function MachinePage() {
  const { role = '' } = useParams();
  const client = useQueryClient();
  const navigate = useNavigate();
  const phone = useMobile();
  const username = useMe().data?.username ?? 'you';
  const { rules, current, attempt } = useExam(role);
  const [sawPreparing, setSawPreparing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const headingRef = useRef<HTMLHeadingElement>(null);
  const state = attempt?.state;
  const machine = attempt?.machine;
  const failed = machine?.state === 'failed' || (state === 'preflight' && sawPreparing);
  if (state === 'preparing' && !sawPreparing) setSawPreparing(true);
  const signedOut = current.error instanceof ReadError && current.error.reason === 'signed_out';
  useEffect(() => {
    if (signedOut) client.setQueryData(ME_KEY, null);
  }, [signedOut, client]);
  // When the page changes under the learner's hands (Cancel is gone), focus moves to the new heading.
  const shown = current.isSuccess ? (failed ? 'failed' : (state ?? 'none')) : null;
  const seen = useRef<string | null>(null);
  useEffect(() => {
    if (shown === null) return;
    if (seen.current !== null && seen.current !== shown) headingRef.current?.focus();
    seen.current = shown;
  }, [shown]);

  const data = rules.data;
  const frame = (body: ReactNode) => (
    <ExamFrame role={role} parts={(data?.parts ?? []).map((p) => p.title)} clock={clockText(data ? data.duration_s * data.time_factor : 0)} note="clock starts when the terminal opens" leave={false}>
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
  if (!attempt || (state !== 'preparing' && state !== 'running' && state !== 'paused' && !failed)) return <Navigate to={`/exam/${role}`} replace />;

  async function cancel() {
    setBusy(true);
    setProblem('');
    const result = await cancelAttempt();
    setBusy(false);
    if (result.ok) {
      client.setQueryData(EXAM_CURRENT_KEY, null);
      void navigate(`/exam/${role}`);
      return;
    }
    if (result.reason === 'signed_out') client.setQueryData(ME_KEY, null);
    else {
      if (result.reason === 'exam_started') void client.invalidateQueries({ queryKey: EXAM_KEY });
      setProblem(EXAM_MESSAGES[result.reason]);
    }
  }

  const tag = (
    <div className="flex flex-wrap items-center gap-3">
      <span className="inline-flex h-[26px] items-center rounded-md bg-accentsoft px-2.5 text-xs font-bold whitespace-nowrap text-accentink">Role exam</span>
      <span className="font-mono text-[13px] text-muted">{role}</span>
    </div>
  );
  const aside = (
    <div className="flex flex-col gap-5">
      <Why />
      <div className="max-md:order-first">
        <Mentor>Read the four tickets first. Then decide where to start.</Mentor>
      </div>
    </div>
  );
  let title = 'Getting your machine ready';
  let main;
  if (failed) {
    title = 'The machine did not start';
    main = (
      <section aria-labelledby="exam-failed" className={card}>
        <h2 id="exam-failed" className="m-0 text-[17px] font-extrabold">
          The machine did not start. Your clock has not started.
        </h2>
        <p className="m-0 text-[15px] leading-[1.55] text-fg2">Nothing was lost. Try again when you are ready.</p>
        <div className="flex flex-wrap items-center gap-3">
          <Link to={`/exam/${role}`} className={primaryBtn}>
            Try again
          </Link>
        </div>
      </section>
    );
  } else if (state === 'preparing' && machine?.state !== 'ready' && machine?.state !== 'running') {
    const view = { state: machine?.state ?? 'preparing', steps: machine?.steps ?? [] } as const;
    main = (
      <div className="flex flex-col gap-4">
        <Steps lab={view} note={<span>Your exam clock starts when the terminal opens, not before.</span>} />
        <CliMirror lab={view} username={username} command="dojo exam" />
        <div className="flex flex-wrap items-center gap-3">
          <button type="button" disabled={busy} aria-busy={busy} onClick={() => void cancel()} className={ghostBtn}>
            {busy ? 'Canceling...' : 'Cancel'}
          </button>
          <p role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
            {problem}
          </p>
        </div>
      </div>
    );
  } else {
    title = 'Your machine is ready';
    main = (
      <section aria-labelledby="exam-ready" className={card}>
        <h2 id="exam-ready" className="m-0 text-[17px] font-extrabold">
          Your machine is ready.
        </h2>
        <p className="m-0 text-[15px] leading-[1.55] text-fg2">
          {state === 'preparing'
            ? 'The clock starts when you open the work day or connect with dojo exam, or in 15 minutes.'
            : 'Your clock is running.'}{' '}
          {phone && 'The work day needs a computer: open this page on one.'}
        </p>
        {!phone && (
          <div>
            <Link to={`/exam/${role}/day`} className={primaryBtn}>
              Open the work day
            </Link>
          </div>
        )}
      </section>
    );
  }
  return frame(
    <>
      <p id="exam-live" role="status" aria-live="polite" className="sr-only">
        {title}
      </p>
      {tag}
      <Headline text={title} headingRef={headingRef} />
      <div className="grid items-start gap-5 md:grid-cols-[1fr_420px] md:gap-6">
        {main}
        {aside}
      </div>
    </>,
  );
}
