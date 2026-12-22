import { useEffect, useState } from 'react';
import { Badge } from '@/components/ui/badge';
import { Label } from '@/components/ui/label';
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select';
import { Spinner } from '@/components/ui/spinner';
import { api } from '../api';
import { Link, navigate } from '../router';
import { onGone, subscribe } from '../stream';

/** A task as GET /tasks lists it; `role` with shared=true. */
interface TaskRow {
  number: number;
  title: string;
  state: string;
  workspace: { name: string };
  role?: string;
}

type Lists = { mine?: TaskRow[]; shared: TaskRow[] };

/** The lists the page shows: the member's own and those shared with them, or the shared alone. */
async function readLists(sharedOnly: boolean): Promise<Lists> {
  const shared = api<{ tasks: TaskRow[] }>('GET', '/tasks', undefined, { shared: true });
  if (sharedOnly) return { shared: (await shared).tasks };
  const [mine, theirs] = await Promise.all([api<{ tasks: TaskRow[] }>('GET', '/tasks'), shared]);
  return { mine: mine.tasks, shared: theirs.tasks };
}

function Rows({ tasks, empty }: { tasks: TaskRow[]; empty: string }) {
  if (tasks.length === 0) return <p className="empty">{empty}</p>;
  return (
    <ul className="list-box">
      {tasks.map((t) => (
        <li key={t.number} className="list-row">
          <Link to={`/ui/tasks/${t.number}`}>
            {t.number} {t.title}
          </Link>{' '}
          <Badge variant={t.state === 'working' ? 'default' : 'secondary'}>{t.state}</Badge>{' '}
          <span className="muted">
            {t.workspace.name}
            {t.role ? ` · ${t.role}` : ''}
          </span>
        </li>
      ))}
    </ul>
  );
}

/** The tasks list: the member's tasks and, under Shared, those they have a role on. */
export function Tasks({ search }: { search: string }) {
  const sharedOnly = new URLSearchParams(search).get('shared') === 'true';
  const [lists, setLists] = useState<Lists>();
  const [failure, setFailure] = useState<string>();
  const [reloads, setReloads] = useState(0);

  useEffect(() => {
    let live = true;
    readLists(sharedOnly).then(
      (l) => live && setLists(l),
      (e: unknown) => live && setFailure(e instanceof Error ? e.message : String(e)),
    );
    return () => {
      live = false;
    };
  }, [sharedOnly, reloads]);

  useEffect(
    () =>
      subscribe({ types: ['task.created', 'task.state', 'task.archived'] }, () =>
        setReloads((r) => r + 1),
      ),
    [],
  );
  useEffect(() => onGone(() => setReloads((r) => r + 1)), []);

  return (
    <div className="sections">
      <h1>Tasks</h1>
      <div className="inline-form">
        <Label htmlFor="shared">Show</Label>
        <NativeSelect
          id="shared"
          name="shared"
          value={sharedOnly ? 'true' : ''}
          onChange={(e) => navigate(e.target.value ? '/ui/tasks?shared=true' : '/ui/tasks')}
        >
          <NativeSelectOption value="">Yours and shared</NativeSelectOption>
          <NativeSelectOption value="true">Shared with you</NativeSelectOption>
        </NativeSelect>
      </div>
      {failure && <p className="notice">{failure}</p>}
      {!lists && !failure && <Spinner className="mx-auto" />}
      {lists?.mine && (
        <>
          <h2>Yours</h2>
          <Rows tasks={lists.mine} empty="No tasks yet." />
        </>
      )}
      {lists && (
        <>
          <h2>Shared</h2>
          <Rows tasks={lists.shared} empty="Nobody shares a task with you." />
        </>
      )}
    </div>
  );
}
