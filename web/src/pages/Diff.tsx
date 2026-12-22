import { Fragment, useEffect, useState } from 'react';
import { toast } from 'sonner';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Spinner } from '@/components/ui/spinner';
import { Textarea } from '@/components/ui/textarea';
import { api } from '../api';
import { Link } from '../router';

/** A task's diff, as GET /tasks/{n}/diff answers it. */
interface TaskDiff {
  base: string;
  files: { path: string; status: string; additions: number; deletions: number }[];
  patch: string;
  truncated: boolean;
  snapshot_at: string | null;
}

/** One line of a hunk; `line` is its number in the new file, none for a deleted line. */
export interface PatchLine {
  kind: 'context' | 'add' | 'del' | 'meta';
  text: string;
  line?: number;
}

export interface Hunk {
  header: string;
  lines: PatchLine[];
}

export interface FilePatch {
  path: string;
  hunks: Hunk[];
}

const HUNK = /^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@/;

/** The path a `--- a/x` or `+++ b/x` line names, '' for /dev/null. */
function pathOf(line: string): string {
  const p = line.slice(4).replace(/\t.*$/, '');
  if (p === '/dev/null') return '';
  return p.replace(/^[ab]\//, '');
}

/**
 * The unified patch as files and hunks, each added or unchanged line
 * numbered as in the new file.
 */
export function parsePatch(patch: string): FilePatch[] {
  const files: FilePatch[] = [];
  let file: FilePatch | undefined;
  let hunk: Hunk | undefined;
  let next = 0;
  let removed = '';
  for (const raw of patch.split('\n')) {
    if (raw.startsWith('diff --git ')) {
      const b = raw.lastIndexOf(' b/');
      file = { path: b >= 0 ? raw.slice(b + 3) : raw.slice(11), hunks: [] };
      files.push(file);
      hunk = undefined;
      removed = '';
      continue;
    }
    if (!file) continue;
    if (!hunk && raw.startsWith('--- ')) {
      removed = pathOf(raw);
      continue;
    }
    if (!hunk && raw.startsWith('+++ ')) {
      file.path = pathOf(raw) || removed || file.path;
      continue;
    }
    const h = HUNK.exec(raw);
    if (h) {
      hunk = { header: raw, lines: [] };
      file.hunks.push(hunk);
      next = Number(h[1]);
      continue;
    }
    if (!hunk) continue;
    const mark = raw[0];
    const text = raw.slice(1);
    if (mark === ' ') hunk.lines.push({ kind: 'context', text, line: next++ });
    else if (mark === '+') hunk.lines.push({ kind: 'add', text, line: next++ });
    else if (mark === '-') hunk.lines.push({ kind: 'del', text });
    else if (mark === '\\') hunk.lines.push({ kind: 'meta', text: raw });
  }
  return files;
}

const MARK = { context: ' ', add: '+', del: '-', meta: '' } as const;
const TONE = {
  context: '',
  add: 'bg-accent',
  del: 'text-destructive',
  meta: 'text-muted-foreground',
};

const message = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** The comment box under a line: the text goes to the agent as a review comment. */
function CommentBox({
  n,
  path,
  line,
  onDone,
}: {
  n: number;
  path: string;
  line: number;
  onDone: () => void;
}) {
  const [text, setText] = useState('');
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<string>();
  const send = async () => {
    setBusy(true);
    try {
      await api('POST', `/tasks/${n}/comments`, { path, line, text });
      toast(`Comment on ${path}:${line} sent`);
      onDone();
    } catch (e) {
      setRefusal(message(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="sections py-2">
      <Textarea
        name="comment"
        aria-label={`Comment on ${path}:${line}`}
        value={text}
        autoFocus
        onChange={(e) => setText(e.target.value)}
      />
      <div className="actions">
        <Button size="sm" disabled={busy || text.trim() === ''} onClick={() => void send()}>
          Comment
        </Button>
        <Button size="sm" variant="ghost" onClick={onDone}>
          Cancel
        </Button>
      </div>
      {refusal && (
        <Alert variant="destructive">
          <AlertDescription>{refusal}</AlertDescription>
        </Alert>
      )}
    </div>
  );
}

/** A task's diff as files and hunks; a line's number opens a comment on it. */
export function Diff({ n }: { n: number }) {
  const [diff, setDiff] = useState<TaskDiff>();
  const [failure, setFailure] = useState<string>();
  const [open, setOpen] = useState<{ path: string; line: number }>();

  useEffect(() => {
    let live = true;
    api<TaskDiff>('GET', `/tasks/${n}/diff`).then(
      (d) => live && setDiff(d),
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
  }, [n]);

  const title = (
    <h1>
      <Link to="/ui/tasks">Tasks</Link> / <Link to={`/ui/tasks/${n}`}>{n}</Link> / Diff
    </h1>
  );
  if (!diff) {
    return (
      <div className="sections">
        {title}
        {failure ? <p className="notice">{failure}</p> : <Spinner className="mx-auto" />}
      </div>
    );
  }
  const patches = new Map(parsePatch(diff.patch).map((f) => [f.path, f]));
  return (
    <div className="sections">
      {title}
      <p className="meta-line">
        <span>against {diff.base}</span>
        <span>{diff.snapshot_at ? `as it was at ${diff.snapshot_at}` : 'live'}</span>
      </p>
      {diff.truncated && <p className="notice">The diff is cut at 1 MiB.</p>}
      {diff.files.length === 0 && <p className="empty">No changes.</p>}
      {diff.files.map((f) => {
        const hunks = patches.get(f.path)?.hunks ?? [];
        return (
          <section key={f.path} data-file={f.path} className="sections">
            <h2>
              {f.path} <Badge variant="secondary">{f.status}</Badge>{' '}
              <span className="muted">
                +{f.additions} −{f.deletions}
              </span>
            </h2>
            {hunks.length === 0 && <p className="empty">No text changes shown.</p>}
            {hunks.map((h, i) => (
              <div key={i} className="font-mono text-sm">
                <div className="text-muted-foreground whitespace-pre">{h.header}</div>
                {h.lines.map((l, j) => {
                  const here = open?.path === f.path && open.line === l.line;
                  return (
                    <Fragment key={j}>
                      <div data-kind={l.kind} className={`flex items-center gap-2 ${TONE[l.kind]}`}>
                        {l.line !== undefined ? (
                          <Button
                            variant="ghost"
                            size="sm"
                            data-line={l.line}
                            aria-label={`Comment on line ${l.line}`}
                            onClick={() => setOpen({ path: f.path, line: l.line! })}
                          >
                            {l.line}
                          </Button>
                        ) : (
                          <span className="w-12 shrink-0" />
                        )}
                        <span className="whitespace-pre">
                          {MARK[l.kind]}
                          {l.text}
                        </span>
                      </div>
                      {here && l.line !== undefined && (
                        <CommentBox
                          n={n}
                          path={f.path}
                          line={l.line}
                          onDone={() => setOpen(undefined)}
                        />
                      )}
                    </Fragment>
                  );
                })}
              </div>
            ))}
          </section>
        );
      })}
    </div>
  );
}
