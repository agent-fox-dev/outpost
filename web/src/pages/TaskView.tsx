import { useEffect, useState } from 'react';
import { toast } from 'sonner';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { Label } from '@/components/ui/label';
import { Spinner } from '@/components/ui/spinner';
import { Textarea } from '@/components/ui/textarea';
import { api, ApiError } from '../api';
import { useConfirm } from '../confirm';
import { Link } from '../router';
import { onGone, subscribe } from '../stream';
import { merge } from '../transcript';

/** A task, as GET /tasks/{n} answers it. */
interface Task {
  number: number;
  title: string;
  state: string;
  owner: string;
  branch: string;
  workspace: { id: string; name: string };
  agent: string;
  model: string;
}

/** One event of a task's transcript. */
interface Entry {
  seq: number;
  kind: string;
  author: string | null;
  data: Record<string, unknown>;
}

interface Access {
  general: 'private' | 'team_watch' | 'team_drive';
  grants: { user: { id: string; username: string }; role: 'watcher' | 'driver' }[];
}

type Role = 'owner' | 'driver' | 'watcher';

/** What a take-over answered: where the branch was pushed. */
interface TakenOver {
  branch: string;
  remote: string;
  head: string;
}

/** Every event of the transcript after seq, read page by page. */
async function readTranscript(n: number, after: number): Promise<Entry[]> {
  const out: Entry[] = [];
  let next: number | null = after;
  while (next !== null) {
    const page: { events: Entry[]; next_after: number | null } = await api(
      'GET',
      `/tasks/${n}/transcript`,
      undefined,
      { after: next, limit: 500 },
    );
    out.push(...page.events);
    next = page.next_after;
  }
  return out;
}

/** A service the task's last start declared. */
interface Service {
  name: string;
  port: number | null;
  running: boolean;
}

/**
 * Opens the preview of the port in a new tab: the tab is opened at the
 * click, so no popup blocker stops it, and pointed at the preview once
 * the server answers, without a way back to this page.
 */
async function openPreview(n: number, port: number) {
  const tab = window.open('', '_blank');
  if (tab) tab.opener = null;
  try {
    const { url } = await api<{ url: string }>('POST', `/tasks/${n}/previews`, { port });
    if (tab) tab.location.href = new URL(url, location.origin).href;
  } catch (e) {
    tab?.close();
    toast.error(`Opening the preview failed: ${e instanceof Error ? e.message : String(e)}`);
  }
}

/** Everything the view shows, read afresh. */
async function readView(n: number) {
  const [me, task, access, team, services] = await Promise.all([
    api<{ id: string }>('GET', '/user'),
    api<Task>('GET', `/tasks/${n}`),
    api<Access>('GET', `/tasks/${n}/access`),
    api<{ members: { id: string; username: string }[] }>('GET', '/team'),
    api<{ services: Service[] }>('GET', `/tasks/${n}/services`),
  ]);
  return {
    task,
    services: services.services,
    access,
    role: roleOf(task, access, me.id),
    names: new Map(team.members.map((m) => [m.id, m.username])),
    entries: await readTranscript(n, 0),
  };
}

/** The member's role on the task. */
function roleOf(task: Task, access: Access, me: string): Role {
  if (task.owner === me) return 'owner';
  const grant = access.grants.find((g) => g.user.id === me)?.role;
  if (grant === 'driver' || access.general === 'team_drive') return 'driver';
  return 'watcher';
}

const text = (v: unknown) => (typeof v === 'string' ? v : JSON.stringify(v));

/** One line of the transcript. */
function Line({ entry, names }: { entry: Entry; names: Map<string, string> }) {
  const { kind, data } = entry;
  switch (kind) {
    case 'user':
      return (
        <li className="list-row">
          <strong>{names.get(entry.author ?? '') ?? 'someone'}</strong> {text(data.text)}
        </li>
      );
    case 'agent':
      return <li className="list-row">{text(data.text)}</li>;
    case 'tool':
      return (
        <li className="list-row muted">
          {data.name !== undefined
            ? `${text(data.name)} ${text(data.input)}`
            : `output: ${text(data.output).slice(0, 2000)}`}
        </li>
      );
    case 'result':
      return (
        <li className="list-row muted">
          {data.is_error ? `The turn failed (${text(data.subtype)})` : 'The turn ended'}
        </li>
      );
    case 'script':
      return (
        <li className="list-row muted">
          {text(data.name)} exited {text(data.exit_code)}
        </li>
      );
    case 'notice':
      return <li className="list-row notice">{text(data.text)}</li>;
    case 'guard':
      return (
        <li className="list-row muted">
          The guard {text(data.state)} {data.summary ? text(data.summary) : ''}
        </li>
      );
    default:
      return null;
  }
}

/** A task's view: its transcript, live, and what the member may do to it. */
export function TaskView({ n }: { n: number }) {
  const confirm = useConfirm();
  const [task, setTask] = useState<Task>();
  const [role, setRole] = useState<Role>('watcher');
  const [access, setAccess] = useState<Access>();
  const [entries, setEntries] = useState<Entry[]>([]);
  const [services, setServices] = useState<Service[]>([]);
  const [names, setNames] = useState(new Map<string, string>());
  const [failure, setFailure] = useState<string>();
  const [message, setMessage] = useState('');
  const [note, setNote] = useState('');
  const [noted, setNoted] = useState(false);
  const [takenOver, setTakenOver] = useState<TakenOver>();

  // A count of the reloads asked for: the stream's 410 asks for one.
  const [reloads, setReloads] = useState(0);

  useEffect(() => {
    let live = true;
    readView(n).then(
      (view) => {
        if (!live) return;
        setTask(view.task);
        setAccess(view.access);
        setRole(view.role);
        setNames(view.names);
        // Lines the stream brought while the read was on its way stay.
        setEntries((live) => merge(view.entries, live));
        setServices(view.services);
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(e instanceof Error ? e.message : String(e)),
    );
    return () => {
      live = false;
    };
  }, [n, reloads]);

  useEffect(() => onGone(() => setReloads((r) => r + 1)), []);

  useEffect(
    () =>
      subscribe({ types: ['task.transcript', 'task.state'], task: n }, (event) => {
        if (event.type === 'task.state') {
          const to = event.data.to;
          if (typeof to === 'string') setTask((t) => (t ? { ...t, state: to } : t));
          return;
        }
        const entry = event.data as unknown as Entry;
        setEntries((before) => {
          const last = before.at(-1)?.seq ?? 0;
          if (entry.seq <= last) return before;
          if (entry.seq > last + 1) {
            // Something came between: read what was missed.
            void readTranscript(n, last).then((missed) =>
              setEntries((now) => {
                const seen = now.at(-1)?.seq ?? 0;
                return [...now, ...missed.filter((m) => m.seq > seen)];
              }),
            );
            return before;
          }
          return [...before, entry];
        });
      }),
    [n],
  );

  const act = async (what: string, call: () => Promise<unknown>) => {
    try {
      await call();
      return true;
    } catch (e) {
      toast.error(
        `${what} failed: ${e instanceof ApiError || e instanceof Error ? e.message : String(e)}`,
      );
      return false;
    }
  };

  const send = async () => {
    if (message.trim() === '') return;
    if (await act('Sending', () => api('POST', `/tasks/${n}/messages`, { text: message }))) {
      setMessage('');
    }
  };

  const stop = async () => {
    const yes = await confirm({
      title: `Stop task ${n}?`,
      description: 'The running turn ends now. Queued messages wait for the next one.',
      action: 'Stop',
    });
    if (yes && (await act('Stopping', () => api('POST', `/tasks/${n}/stop`)))) {
      toast(`Task ${n} stopped`);
    }
  };

  const addNote = async () => {
    if (note.trim() === '') return;
    if (await act('Adding the note', () => api('POST', `/tasks/${n}/notes`, { text: note }))) {
      setNote('');
      setNoted(true);
    }
  };

  const share = async (general: Access['general']) => {
    if (await act('Sharing', () => api('PUT', `/tasks/${n}/access`, { general }))) {
      setAccess((a) => (a ? { ...a, general } : a));
      toast('Access changed');
    }
  };

  const takeOver = async () => {
    try {
      setTakenOver(await api<TakenOver>('POST', `/tasks/${n}/takeover`));
    } catch (e) {
      toast.error(`Taking over failed: ${e instanceof Error ? e.message : String(e)}`);
    }
  };

  if (failure && !task) {
    return (
      <div className="blankslate">
        <h1>Task {n}</h1>
        <p className="muted">{failure}</p>
      </div>
    );
  }
  if (!task) return <Spinner className="mx-auto" />;
  const drives = role !== 'watcher';
  return (
    <div className="sections">
      <h1>
        <Link to="/ui/tasks">Tasks</Link> / {task.number} {task.title}
      </h1>
      <p className="meta-line">
        <span>
          <Badge variant={task.state === 'working' ? 'default' : 'secondary'}>{task.state}</Badge>
        </span>
        <span>{task.workspace.name}</span>
        <span>{task.branch}</span>
        <span>{role}</span>
        {access && <span>{access.general.replace('_', ' ')}</span>}
      </p>
      <div className="actions">
        <Link to={`/ui/tasks/${n}/diff`}>Diff</Link>
        {drives && <Link to={`/ui/tasks/${n}/terminal`}>Terminal</Link>}
        {drives && task.state === 'working' && (
          <Button variant="destructive" size="sm" onClick={() => void stop()}>
            Stop
          </Button>
        )}
        {drives && (
          <Button variant="outline" size="sm" onClick={() => void takeOver()}>
            Take over
          </Button>
        )}
        {role === 'owner' && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="outline" size="sm">
                Share
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent>
              <DropdownMenuItem onSelect={() => void share('private')}>Private</DropdownMenuItem>
              <DropdownMenuItem onSelect={() => void share('team_watch')}>
                Team can watch
              </DropdownMenuItem>
              <DropdownMenuItem onSelect={() => void share('team_drive')}>
                Team can drive
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        )}
      </div>
      {takenOver && (
        <div className="notice-box">
          <p>The work is pushed and the task is yours. To go on with it:</p>
          <pre>
            {`git fetch ${takenOver.remote} ${takenOver.branch}\ngit checkout -B ${takenOver.branch} FETCH_HEAD\n# work, commit, then\ngit push ${takenOver.remote} HEAD:${takenOver.branch}`}
          </pre>
        </div>
      )}
      <h2>Previews</h2>
      {services.length === 0 ? (
        <p className="empty">The task declares no service.</p>
      ) : (
        <ul className="list-box">
          {services.map((s) => (
            <li key={s.name} className="list-row" data-service={s.name} data-port={s.port ?? ''}>
              {s.name}
              {s.port !== null && <span className="muted"> :{s.port}</span>}{' '}
              <Badge variant={s.running ? 'default' : 'secondary'}>
                {s.running ? 'running' : 'stopped'}
              </Badge>{' '}
              {s.port !== null && (
                <Button size="sm" variant="outline" onClick={() => void openPreview(n, s.port!)}>
                  Open
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}
      <h2>Transcript</h2>
      {entries.length === 0 ? (
        <p className="empty">Nothing yet.</p>
      ) : (
        <ol className="list-box">
          {entries.map((e) => (
            <Line key={e.seq} entry={e} names={names} />
          ))}
        </ol>
      )}
      {drives && (
        <>
          <h2>Message</h2>
          <div className="stacked-form">
            <Label htmlFor="message">Send the agent a message</Label>
            <Textarea
              id="message"
              name="message"
              value={message}
              onChange={(e) => setMessage(e.target.value)}
            />
            <Button onClick={() => void send()}>Send</Button>
          </div>
          <h2>Note</h2>
          <div className="stacked-form">
            <Label htmlFor="note">A note for the task's next session</Label>
            <Textarea
              id="note"
              name="note"
              value={note}
              onChange={(e) => setNote(e.target.value)}
            />
            <Button variant="outline" onClick={() => void addNote()}>
              Add note
            </Button>
            {noted && <p className="muted">The note waits for the next session.</p>}
          </div>
        </>
      )}
    </div>
  );
}
