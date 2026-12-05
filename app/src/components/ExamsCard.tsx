import { useId, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router';
import { Toggle } from './Toggle';
import { ME_KEY, type Me } from '../lib/me';
import { canTestOut, useTestOut } from '../lib/record';
import { PATCH_MESSAGES, patchMe, type PatchFailure } from '../lib/settings';

/** S1 Exams: extra time for every exam (3.13) and, where the exam allows it, Test out. */
export function ExamsCard({ me }: { me: Me }) {
  const queryClient = useQueryClient();
  const id = useId();
  const [pending, setPending] = useState(false);
  const [failure, setFailure] = useState<PatchFailure | null>(null);
  const testOut = useTestOut('support-l1');
  const put = (m: Me | null) => queryClient.setQueryData(ME_KEY, m);

  async function onToggle(extra_time: boolean) {
    if (pending) return;
    const previous = me.extra_time ?? false;
    setPending(true);
    setFailure(null);
    put({ ...me, extra_time });
    const result = await patchMe({ extra_time });
    setPending(false);
    if (result.ok) return put({ ...me, ...result.me });
    if (result.reason === 'signed_out') return put(null);
    put({ ...me, extra_time: previous });
    setFailure(result.reason);
  }

  return (
    <section className="flex flex-col gap-3 rounded-2xl border border-line bg-surface p-5" aria-labelledby={`${id}-t`}>
      <h2 id={`${id}-t`} className="m-0 text-base font-extrabold">
        Exams
      </h2>
      <Toggle
        title="Extra time (1.5x) on role exams"
        hint="For dyslexia, ADHD or any reason you need it. No proof asked. Applies to the next exam you start."
        checked={me.extra_time ?? false}
        onChange={(on) => void onToggle(on)}
        describedBy={id}
      />
      <p id={id} role="status" aria-live="polite" className="m-0 text-[13px] font-semibold text-bad empty:hidden">
        {failure ? PATCH_MESSAGES[failure] : ''}
      </p>
      {canTestOut(testOut.data) && (
        <div className="flex flex-col gap-3 border-t border-line pt-3.5 md:flex-row md:items-center md:justify-between md:gap-4">
          <span className="flex flex-col gap-0.5">
            <span className="text-sm font-bold">Test out of Support L1</span>
            <span className="text-[13px] text-muted">Already work in support? Take the role exam now and skip its tickets.</span>
          </span>
          <Link to="/exam/support-l1" className="inline-flex h-11 flex-none items-center justify-center rounded-[10px] border border-line bg-surface px-3.5 text-sm font-bold text-fg no-underline md:h-10">
            See the Support L1 exam
          </Link>
        </div>
      )}
    </section>
  );
}
