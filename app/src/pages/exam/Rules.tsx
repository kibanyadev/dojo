import { useEffect, useRef, useState, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useNavigate, useParams } from 'react-router';
import { ExamFrame, ExamMark } from '../../components/ExamFrame';
import { Mentor } from '../../components/Mentor';
import { cancelAttempt, clockText, countWord, createAttempt, durationText, EXAM_CURRENT_KEY, EXAM_KEY, EXAM_MESSAGES, reasonText, startAttempt, useExam, type ExamAttempt, type ExamCheck, type ExamResult, type ExamRules } from '../../lib/exam';
import { ME_KEY } from '../../lib/me';
import { useOffline } from '../../lib/offline';
import { useMobile } from '../../lib/phone';
import { READ_MESSAGES, ReadError } from '../../lib/read';
import { CopyCommand } from '../Today';

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg no-underline disabled:opacity-45';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-transparent px-[18px] text-[15px] font-bold text-fg2 no-underline hover:text-fg';
const row = 'flex items-start gap-2.5 text-sm leading-[1.45]';

function Bullets({ rules }: { rules: ExamRules }) {
  const total = durationText(rules.duration_s * rules.time_factor);
  const lines = [
    'A work day on our machine: a ticket, a vague brief, an incident and a handoff',
    'No hints and no AI; man pages and docs are fine',
    `${total} in total; you can pause once, up to ${Math.round(rules.pause_s / 60)} minutes`,
    'Every fix is checked after a reboot',
    `${countWord(rules.parts.length)} parts, ${countWord(rules.items_total).toLowerCase()} scored items. Pass ${rules.pass_items} of ${rules.items_total}. The defend step is feedback only. Your result arrives by email. A pass is checked by a person first, usually within one working day. Retry 7 days after your result`,
    rules.time_factor > 1 ? 'Extra time is on, so the clock above already includes it' : 'Need more time? Turn on extra time in Settings before you start',
  ];
  return (
    <section aria-labelledby="exam-how" className={card}>
      <h2 id="exam-how" className="m-0 text-base font-extrabold">
        How the exam works
      </h2>
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {lines.map((t) => (
          <li key={t} className={row}>
            <span aria-hidden="true" className="mx-[7px] mt-2 size-1.5 flex-none rounded-full bg-fg2" />
            <span>{t}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}

// The server lines block Start; the CLI lines only advise (R60), and each unknown one folds into one "run dojo exam check" line.
function lineOf(c: ExamCheck): { state: 'ok' | 'failed' | 'warn' | 'waiting'; text: string } {
  const ok = c.status === 'ok';
  switch (c.id) {
    case 'rules':
      return { state: ok ? 'ok' : 'failed', text: ok ? 'You meet every rule of the exam' : 'A rule of the exam is not met any more. Reload this page' };
    case 'hosted_lab':
      return { state: ok ? 'ok' : 'failed', text: ok ? 'No other labs running' : 'A hosted lab is running. Stop it, then start the exam' };
    case 'exam_slot':
      return { state: ok ? 'ok' : 'failed', text: ok ? 'An exam machine is free' : 'All exam machines are in use. Try again in a few minutes' };
    case 'cli_version':
      return { state: ok ? 'ok' : 'warn', text: ok ? `dojo CLI ${c.version ?? ''}, the version the exam needs` : `dojo CLI ${c.version ?? ''} is older than the exam needs. Update it` };
    case 'ssh':
      return { state: ok ? 'ok' : 'warn', text: ok ? 'Exam server reachable over ssh' : c.status === 'skipped' ? 'ssh was not checked' : 'Your terminal could not reach the exam server over ssh' };
    case 'local_lab':
      return { state: ok ? 'ok' : 'warn', text: ok ? 'No lab running on your computer' : 'A lab is running on your computer. Stop it with dojo stop' };
  }
}

function Preflight({ rules, attempt, checked, onChecked }: { rules: ExamRules; attempt: ExamAttempt; checked: boolean; onChecked: (v: boolean) => void }) {
  const checks = attempt.preflight ?? [];
  const unknown = checks.some((c) => c.status === 'unknown');
  const lines = checks.filter((c) => c.status !== 'unknown').map((c) => ({ key: c.id, ...lineOf(c) }));
  const ready = lines.filter((l) => l.state === 'ok').length + (checked ? 1 : 0);
  const total = checks.filter((c) => c.status !== 'unknown').length + (unknown ? 1 : 0) + 1;
  const free = rules.duration_s * rules.time_factor;
  const hours = Number.isInteger(free / 3600) ? `${free / 3600} free hours` : `${durationText(free)} free`;
  return (
    <section aria-labelledby="exam-check" className={`${card} p-[22px]`}>
      <div className="flex items-center justify-between">
        <h2 id="exam-check" className="m-0 text-base font-extrabold">
          Checking your setup
        </h2>
        <span className="inline-flex h-[26px] items-center rounded-md bg-surface2 px-2.5 font-mono text-xs font-bold whitespace-nowrap text-fg2">
          {ready} of {total} ready
        </span>
      </div>
      {lines.map((l) => (
        <div key={l.key} className={row}>
          <ExamMark state={l.state} />
          <span>{l.text}</span>
        </div>
      ))}
      {unknown && (
        <>
          <div className={row}>
            <ExamMark state="waiting" />
            <span>Run dojo exam check in your terminal</span>
          </div>
          <CopyCommand command="dojo exam check" />
        </>
      )}
      <label className={`${row} cursor-pointer`}>
        <input type="checkbox" checked={checked} onChange={(e) => onChecked(e.target.checked)} className="mt-0.5 size-5 flex-none accent-accent" />
        <span>I have {hours} for this</span>
      </label>
    </section>
  );
}

function Reasons({ rules, onTestOut, busy }: { rules: ExamRules; onTestOut: () => void; busy: boolean }) {
  const only = rules.reasons.every((r) => r.code === 'tickets_left');
  return (
    <ul className="m-0 flex list-none flex-col gap-3 p-0">
      {rules.reasons.map((r) => {
        const t = reasonText(r, rules.title);
        return (
          <li key={r.code} className={row}>
            <ExamMark state="failed" />
            <span>
              {t.text}{' '}
              {t.to && (
                <Link to={t.to} className="font-bold text-accentink">
                  {t.link}
                </Link>
              )}
            </span>
          </li>
        );
      })}
      {only && rules.test_out_allowed && (
        <li>
          <button type="button" disabled={busy} onClick={onTestOut} className="inline-flex h-11 items-center rounded-[10px] border border-ctl bg-surface px-3.5 text-sm font-bold text-fg disabled:opacity-45">
            Test out
          </button>
        </li>
      )}
    </ul>
  );
}

/** L6, rules and preflight (technical-design 3.13): `/exam/:role`. */
export function RulesPage() {
  const { role = '' } = useParams();
  const client = useQueryClient();
  const navigate = useNavigate();
  const phone = useMobile();
  const offline = useOffline();
  const { rules, current, attempt } = useExam(role);
  const [checked, setChecked] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  // A second click before React re-renders the disabled button must not send a second request.
  const sending = useRef(false);
  const failure = [rules.error, current.error].find((e) => e instanceof ReadError);
  const signedOut = failure instanceof ReadError && failure.reason === 'signed_out';
  useEffect(() => {
    if (signedOut) client.setQueryData(ME_KEY, null);
  }, [signedOut, client]);

  const data = rules.data;
  const frame = (body: ReactNode) => (
    <ExamFrame role={role} parts={(data?.parts ?? []).map((p) => p.title)} clock={clockText(data ? data.duration_s * data.time_factor : 0)} note={'no hints · no AI\nclock not started'}>
      {body}
    </ExamFrame>
  );
  if (rules.isPending || current.isPending) return frame(<p role="status" className="m-0 text-muted">Loading...</p>);
  if (!data || current.isError) {
    const gone = rules.error instanceof ReadError && rules.error.reason === 'not_found';
    return frame(
      <div role="alert" className="flex flex-col items-start gap-3">
        <p className="m-0 text-bad">{gone ? 'There is no exam for this role.' : READ_MESSAGES[failure instanceof ReadError ? failure.reason : 'failed']}</p>
        {!gone && (
          <button type="button" onClick={() => void client.invalidateQueries({ queryKey: EXAM_KEY })} className={ghostBtn}>
            Retry
          </button>
        )}
      </div>,
    );
  }
  if (attempt && ['preparing', 'running', 'paused'].includes(attempt.state)) return <Navigate to={`/exam/${role}/machine`} replace />;
  if (attempt && ['submitted', 'grade_pending'].includes(attempt.state)) return <Navigate to={`/exam/${role}/result`} replace />;

  function settle(result: ExamResult, then: (a: ExamAttempt | null) => void) {
    setBusy(false);
    if (result.ok) {
      setProblem('');
      then(result.attempt);
      return;
    }
    if (result.reason === 'signed_out') client.setQueryData(ME_KEY, null);
    else {
      if (result.reason !== 'exam_full' && result.reason !== 'rate_limited' && result.reason !== 'failed') void client.invalidateQueries({ queryKey: EXAM_KEY });
      setProblem(EXAM_MESSAGES[result.reason]);
    }
  }
  const run = async (call: () => Promise<ExamResult>, then: (a: ExamAttempt | null) => void) => {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setProblem('');
    const result = await call();
    sending.current = false;
    settle(result, then);
  };
  const create = (testOut: boolean) => run(() => createAttempt(role, testOut), (a) => client.setQueryData(EXAM_CURRENT_KEY, a));
  const start = () =>
    run(startAttempt, (a) => {
      client.setQueryData(EXAM_CURRENT_KEY, a);
      void navigate(`/exam/${role}/machine`);
    });
  const notNow = async () => {
    if (!attempt || !['preflight', 'preparing'].includes(attempt.state)) return void navigate('/path');
    await run(cancelAttempt, () => {
      client.setQueryData(EXAM_CURRENT_KEY, null);
      void navigate('/path');
    });
  };

  const preflight = attempt?.state === 'preflight' && data.can_start ? attempt : null;
  const serverOk = (preflight?.preflight ?? []).filter((c) => ['rules', 'hosted_lab', 'exam_slot'].includes(c.id)).every((c) => c.status === 'ok');
  const alert = (
    <p role="alert" className="m-0 text-sm font-semibold text-bad empty:hidden">
      {problem}
    </p>
  );
  const notNowBtn = (
    <button type="button" disabled={busy} onClick={() => void notNow()} className={ghostBtn}>
      Not now
    </button>
  );
  const computer = <p className="m-0 text-sm leading-[1.55] text-fg2">The work day needs a computer. Open this page on one. Your clock has not started.</p>;

  let side: ReactNode;
  if (!data.can_start) {
    side = (
      <section aria-labelledby="exam-side" className={card}>
        <h2 id="exam-side" className="m-0 text-base font-extrabold">
          Not ready to start
        </h2>
        <Reasons rules={data} busy={busy || offline} onTestOut={() => void create(true)} />
        {attempt && ['published', 'appealed'].includes(attempt.state) && (
          <Link to={`/exam/${role}/result`} className="text-sm font-bold">
            See your last result
          </Link>
        )}
        {alert}
      </section>
    );
  } else if (preflight) {
    side = (
      <section aria-labelledby="exam-side" className={card}>
        <h2 id="exam-side" className="m-0 text-base font-extrabold">
          Ready when the list is green
        </h2>
        <p className="m-0 text-sm leading-[1.55] text-fg2">Starting opens the clock: {durationText(data.duration_s * data.time_factor)}, one pause of up to {Math.round(data.pause_s / 60)} minutes. Your answers save as you go.</p>
        {phone ? computer : null}
        <div className="flex flex-wrap gap-2.5">
          <button type="button" disabled={!serverOk || !checked || busy || offline || phone} aria-busy={busy} onClick={() => void start()} className={primaryBtn}>
            {busy ? 'Starting...' : 'Start the exam'}
          </button>
          {notNowBtn}
        </div>
        {alert}
      </section>
    );
  } else {
    side = (
      <section aria-labelledby="exam-side" className={card}>
        <h2 id="exam-side" className="m-0 text-base font-extrabold">
          Before you start
        </h2>
        <p className="m-0 text-sm leading-[1.55] text-fg2">Find a quiet {durationText(data.duration_s * data.time_factor)}. Your connection stays on the exam server, so close other labs. Your answers save as you go.</p>
        {phone ? computer : null}
        <div className="flex flex-wrap gap-2.5">
          <button type="button" disabled={busy || offline || phone} aria-busy={busy} onClick={() => void create(false)} className={primaryBtn}>
            {busy ? 'Opening...' : 'Start the exam'}
          </button>
          {notNowBtn}
        </div>
        {alert}
      </section>
    );
  }

  return frame(
    <>
      <div className="flex flex-col gap-2">
        <span className="font-mono text-[13px] text-muted">{data.title} · exam</span>
        <h1 className="m-0 text-[30px] leading-[1.06] font-extrabold tracking-[-1px] md:text-[44px] md:tracking-[-1.5px]">
          Ready for{' '}
          <span style={{ background: 'var(--hlbg)', WebkitBackgroundClip: 'text', backgroundClip: 'text', color: 'transparent' }}>a work day</span>?
        </h1>
      </div>
      <div className="grid items-start gap-3.5 md:grid-cols-[1fr_380px] md:gap-x-6 md:gap-y-[18px]">
        <div className="min-w-0 md:col-start-1 md:row-start-1">
          {preflight ? (
            <Preflight rules={data} attempt={preflight} checked={checked} onChecked={setChecked} />
          ) : (
            <Mentor>Before the exam. You have done every one of these before. Read the whole queue first, then pick where to start.</Mentor>
          )}
        </div>
        <div className="md:col-start-2 md:row-span-2 md:row-start-1">{side}</div>
        <div className="min-w-0 md:col-start-1 md:row-start-2">
          <Bullets rules={data} />
        </div>
      </div>
    </>,
  );
}
