import { useEffect, type ReactNode } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useParams } from 'react-router';
import { ExamFrame } from '../../components/ExamFrame';
import { defendOpen, EXAM_KEY, LOST_MESSAGE, useExam, type ExamAttempt } from '../../lib/exam';
import { hhmm } from '../../lib/examClock';
import { ME_KEY } from '../../lib/me';
import { READ_MESSAGES, ReadError } from '../../lib/read';
import { Mentor } from '../../components/Mentor';
import { Headline } from '../Today';
import { Defend, DefendPreparing } from './Defend';
import { Published } from './Published';

const card = 'flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5';
const primaryBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border-0 bg-accent px-[18px] text-[15px] font-bold text-accentfg no-underline';
const ghostBtn = 'inline-flex h-11 items-center justify-center rounded-[10px] border border-line bg-surface px-[18px] text-[15px] font-bold text-fg no-underline';

type Row = { title: string; note: string; state: 'done' | 'now' | 'waiting' };

function Steps({ rows }: { rows: Row[] }) {
  return (
    <ol className="m-0 flex list-none flex-col gap-3 p-0">
      {rows.map((r) => (
        <li key={r.title} className={`flex items-center gap-3 rounded-xl border px-3.5 py-3 ${r.state === 'now' ? 'border-accent bg-accentsoft' : 'border-line'}`}>
          <span aria-hidden="true" className={`size-2.5 flex-none rounded-full ${r.state === 'done' ? 'bg-ok' : r.state === 'now' ? 'bg-accent' : 'bg-ctl'}`} />
          <span className="min-w-0 flex-1">
            <span className="block text-sm font-bold">{r.title}</span>
            <span className="block text-[13px] text-muted">{r.note}</span>
          </span>
          <span className="font-mono text-xs text-muted">{r.state === 'now' ? 'in progress' : r.state}</span>
        </li>
      ))}
    </ol>
  );
}

/** L6 Submitted: the wait after defend. A pass waits for a person (grade_pending); otherwise the work is still being scored. */
function Submitted({ attempt }: { attempt: ExamAttempt }) {
  const pass = attempt.state === 'grade_pending';
  const at = attempt.submitted_at ? hhmm(attempt.submitted_at) : '';
  const skipped = defendOpen(attempt)?.answers.every((a) => a === '') ?? true;
  const rows: Row[] = [
    { title: `Submitted${at ? ` · ${at}` : ''}`, note: 'Your answers are saved', state: 'done' },
    { title: 'Defend step closed', note: skipped ? 'Skipped. Feedback only, not scored' : 'Sent. Feedback only, not scored', state: 'done' },
    pass ? { title: 'Fixes checked after a reboot', note: 'By machine', state: 'done' } : { title: 'Checking your work', note: 'Fixes after a reboot, then your written answers', state: 'now' },
    ...(pass ? [{ title: 'A person checks your pass', note: 'In progress', state: 'now' } as Row] : []),
    { title: 'Result by email and here', note: pass ? 'Usually within one working day' : 'Soon after the check ends', state: 'waiting' },
  ];
  return (
    <div className="grid items-start gap-6 md:grid-cols-[1fr_380px]">
      <div className="flex min-w-0 flex-col gap-4">
        {pass && <Mentor>You worked the whole day. Your work scored as a pass. I read it myself before it becomes official, so give me until tomorrow morning.</Mentor>}
        <div className={card}>
          <div className="text-base font-extrabold">What happens now</div>
          <Steps rows={rows} />
        </div>
      </div>
      <div className={card}>
        <div className="text-base font-extrabold">While you wait</div>
        <p className="m-0 text-sm leading-[1.45]">Nothing to do. Your hosted machine was deleted.</p>
        <p className="m-0 text-sm leading-[1.45]">You do not need to keep this page open. We email you.</p>
        <p className="m-0 text-[13px] leading-[1.55] text-muted">If the check finds a problem, the email explains it and you can retry 7 days after it arrives. Your work stays in your record either way.</p>
        <div>
          <Link to="/today" className={ghostBtn}>
            Back to Today
          </Link>
        </div>
      </div>
    </div>
  );
}

function Ended({ title, children, role }: { title: string; children: ReactNode; role: string }) {
  return (
    <div className="mx-auto flex w-full max-w-[760px] flex-col gap-5">
      <Headline text={title} />
      <div className={card}>
        {children}
        <div className="flex flex-wrap gap-2.5">
          <Link to={`/exam/${role}`} className={primaryBtn}>
            Start again
          </Link>
          <Link to="/today" className={ghostBtn}>
            Back to Today
          </Link>
        </div>
      </div>
    </div>
  );
}

/** `/exam/:role/result` (technical-design 3.13): defend, the waits, the published result, voided and lost. */
export function ResultPage() {
  const { role = '' } = useParams();
  const client = useQueryClient();
  const { rules, current, attempt } = useExam(role);
  const signedOut = current.error instanceof ReadError && current.error.reason === 'signed_out';
  useEffect(() => {
    if (signedOut) client.setQueryData(ME_KEY, null);
  }, [signedOut, client]);

  const names = (rules.data?.parts ?? []).map((p) => p.title);
  const frame = (body: ReactNode, note = '') => (
    <ExamFrame role={role} parts={names} states={names.map(() => 'done' as const)} clock={attempt?.state === 'published' || attempt?.state === 'appealed' ? 'result' : 'submitted'} note={note} leave={false}>
      {body}
    </ExamFrame>
  );
  if (current.isPending) return frame(<p role="status" className="m-0 text-muted">Loading...</p>);
  if (current.isError) {
    const reason = current.error instanceof ReadError ? current.error.reason : 'failed';
    return frame(
      <div role="alert" className="flex flex-col items-start gap-3">
        <p className="m-0 text-bad">{READ_MESSAGES[reason]}</p>
        <button type="button" onClick={() => void client.invalidateQueries({ queryKey: EXAM_KEY })} className={ghostBtn}>
          Retry
        </button>
      </div>,
    );
  }
  if (!attempt || attempt.state === 'preflight') return <Navigate to={`/exam/${role}`} replace />;
  if (attempt.state === 'preparing') return <Navigate to={`/exam/${role}/machine`} replace />;
  if (attempt.state === 'running' || attempt.state === 'paused') return <Navigate to={`/exam/${role}/day`} replace />;
  if (attempt.state === 'published' || attempt.state === 'appealed') return frame(<Published attempt={attempt} />);
  if (attempt.state === 'lost') {
    return frame(
      <Ended title="Your exam machine stopped working." role={role}>
        <p className="m-0 text-sm leading-[1.55] text-fg2">{LOST_MESSAGE}</p>
      </Ended>,
    );
  }
  if (attempt.state === 'voided') {
    return frame(
      <Ended title="This attempt was voided." role={role}>
        <p className="m-0 text-sm leading-[1.55] text-fg2">It does not count, and you can start again now. The reason is in your inbox.</p>
        <div>
          <Link to="/inbox" className="text-sm font-bold">
            Open your inbox
          </Link>
        </div>
      </Ended>,
    );
  }
  if (attempt.state === 'submitted' && attempt.defend?.preparing) return <DefendPreparing role={role} parts={names} attempt={attempt} />;
  const defend = attempt.state === 'submitted' && attempt.defend && !attempt.defend.preparing && !attempt.defend.closed;
  if (defend) return <Defend key={attempt.id} role={role} parts={names} attempt={attempt} receivedAt={current.dataUpdatedAt} />;
  return frame(
    <>
      <div className="flex flex-col gap-2">
        <span className="font-mono text-[13px] text-muted">{attempt.role_title} exam</span>
        <Headline text={attempt.state === 'grade_pending' ? 'Submitted. Checking your pass.' : 'Submitted. Checking your work.'} />
      </div>
      <Submitted attempt={attempt} />
    </>,
  );
}

