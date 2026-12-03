import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router';
import { fetchLab, hoursUsedText, LAB_KEY, LAB_MESSAGES, startLab } from '../lib/lab';
import { ME_KEY, useMe } from '../lib/me';
import { useOffline } from '../lib/offline';

const btn =
  'inline-flex h-11 items-center justify-center rounded-[10px] border border-ctl bg-surface px-3.5 text-sm font-bold text-fg no-underline disabled:opacity-45';

/** A lab that is still the learner's to use; an ended or failed row (kept 10 minutes for H1) does not block a new start. */
const ACTIVE = new Set(['queued', 'preparing', 'stopping']);

/**
 * L3 and O5, only while `hosted_open` is true (the caller checks): "Start on a hosted machine" sends `POST /v1/labs` and opens H1;
 * with a lab already running it is a link to H1 instead, and a `409 lab_open` opens H1 on the lab that is running (3.11).
 */
export function HostedStart({ itemId, terminalLink = true }: { itemId: string; terminalLink?: boolean }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const offline = useOffline();
  const quota = useMe().data?.quota;
  const lab = useQuery({ queryKey: LAB_KEY, queryFn: fetchLab, retry: false });
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');

  if (lab.isPending) return null;
  if (lab.data?.state === 'ready' || lab.data?.state === 'running') {
    // L3 draws this link itself on every ticket and passes terminalLink={false}, so there is exactly one.
    return terminalLink ? (
      <Link to="/lab" className={btn}>
        Open the terminal
      </Link>
    ) : null;
  }
  if (lab.data && ACTIVE.has(lab.data.state)) {
    return (
      <Link to="/lab" className={btn}>
        Your hosted lab
      </Link>
    );
  }

  async function start() {
    setBusy(true);
    setProblem('');
    const result = await startLab(itemId);
    setBusy(false);
    if (result.ok) {
      client.setQueryData(LAB_KEY, result.lab);
      void navigate('/lab');
      return;
    }
    if (result.reason === 'lab_open') {
      void client.invalidateQueries({ queryKey: LAB_KEY });
      void navigate('/lab');
      return;
    }
    if (result.reason === 'signed_out') {
      client.setQueryData(ME_KEY, null);
      return;
    }
    setProblem(result.reason === 'hours_used' ? hoursUsedText(quota) : LAB_MESSAGES[result.reason]);
  }

  return (
    <div className="flex flex-col gap-1">
      <button type="button" disabled={busy || offline} aria-busy={busy} onClick={() => void start()} className={btn}>
        {busy ? 'Starting...' : 'Start on a hosted machine'}
      </button>
      <p role="alert" className="m-0 text-[13px] font-semibold text-bad empty:hidden">
        {problem}
      </p>
    </div>
  );
}
