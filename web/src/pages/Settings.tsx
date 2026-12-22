import { type FormEvent, type ReactNode, useEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select';
import { Spinner } from '@/components/ui/spinner';
import { api } from '../api';
import { useConfirm } from '../confirm';
import { Link } from '../router';

interface Member {
  id: string;
  username: string;
  email: string;
  role: 'admin' | 'member';
}

/** Who is looking: their id, whether they are an Admin, and the team's members. */
interface Viewer {
  id: string;
  admin: boolean;
  members: Member[];
}

const message = (e: unknown) => (e instanceof Error ? e.message : String(e));

async function readViewer(): Promise<Viewer> {
  const [me, team] = await Promise.all([
    api<{ id: string }>('GET', '/user'),
    api<{ members: Member[] }>('GET', '/team'),
  ]);
  const admin = team.members.some((m) => m.id === me.id && m.role === 'admin');
  return { id: me.id, admin, members: team.members };
}

/**
 * Reads what the page shows, again whenever `reload` is called, and
 * answers it with the failure of the last read.
 */
function useRead<T>(read: () => Promise<T>, deps: unknown[]) {
  const [value, setValue] = useState<T>();
  const [failure, setFailure] = useState<string>();
  const [reloads, setReloads] = useState(0);
  useEffect(() => {
    let live = true;
    read().then(
      (v) => {
        if (!live) return;
        setValue(v);
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
    // The page's own inputs decide when to read again.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, reloads]);
  return { value, setValue, failure, reload: () => setReloads((r) => r + 1) };
}

/** The settings' frame: its title, the pages a viewer may open, and the page. */
function Frame({ viewer, children }: { viewer?: Viewer; children: ReactNode }) {
  return (
    <div className="sections">
      <h1>Settings</h1>
      <nav className="actions" aria-label="Settings">
        <Link to="/ui/settings">Account</Link>
        <Link to="/ui/settings/workspaces">Workspaces</Link>
        <Link to="/ui/settings/team">Team</Link>
        {viewer?.admin && <Link to="/ui/settings/audit">Audit</Link>}
      </nav>
      {children}
    </div>
  );
}

/** A refusal, under the field it concerns. */
function Refusal({ text }: { text?: string }) {
  return text ? <p className="notice">{text}</p> : null;
}

/**
 * One field saved by a request of its own: its message stays under it,
 * and its value stays as typed when the change is refused.
 */
function Field({
  field,
  label,
  initial,
  type = 'text',
  hint,
  onSave,
}: {
  field: string;
  label: string;
  initial: string;
  type?: string;
  hint?: string;
  onSave: (value: string) => Promise<void>;
}) {
  const [value, setValue] = useState(initial);
  const [refusal, setRefusal] = useState<string>();
  const [busy, setBusy] = useState(false);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    try {
      await onSave(value);
      setRefusal(undefined);
      toast(`Saved: ${label}`);
    } catch (err) {
      setRefusal(message(err));
    } finally {
      setBusy(false);
    }
  };
  const id = `field-${field}`;
  return (
    <form className="stacked-form" data-field={field} onSubmit={(e) => void submit(e)}>
      <Label htmlFor={id}>{label}</Label>
      <Input
        id={id}
        name={field}
        type={type}
        value={value}
        aria-invalid={refusal ? true : undefined}
        placeholder={hint}
        onChange={(e) => setValue(e.target.value)}
      />
      <Refusal text={refusal} />
      <Button type="submit" size="sm" disabled={busy}>
        Save
      </Button>
    </form>
  );
}

/** The member's own settings: agent accounts, secrets and the brief. */
export function AccountSettings() {
  const confirm = useConfirm();
  const viewer = useRead(readViewer, []);
  const accounts = useRead(
    () =>
      api<{ accounts: { id: string; agent: string; kind: string; name: string }[] }>(
        'GET',
        '/me/accounts',
      ),
    [],
  );
  const secrets = useRead(
    () => api<{ secrets: { name: string; updated_at: string }[] }>('GET', '/me/secrets'),
    [],
  );
  const brief = useRead(
    () => api<{ time: string | null; tz: string }>('GET', '/me/brief/settings'),
    [],
  );

  const [agent, setAgent] = useState('claude-code');
  const [kind, setKind] = useState('api_key');
  const [name, setName] = useState('');
  const [credential, setCredential] = useState('');
  const [accountRefusal, setAccountRefusal] = useState<string>();
  const [secretName, setSecretName] = useState('');
  const [secretValue, setSecretValue] = useState('');
  const [secretRefusal, setSecretRefusal] = useState<string>();

  const connect = async (e: FormEvent) => {
    e.preventDefault();
    try {
      await api('POST', '/me/accounts', { agent, kind, name, credential });
      setAccountRefusal(undefined);
      setName('');
      setCredential('');
      toast(`Connected the account ${name}`);
      accounts.reload();
    } catch (err) {
      setAccountRefusal(message(err));
    }
  };
  const removeAccount = async (id: string, label: string) => {
    const yes = await confirm({
      title: `Remove the account ${label}?`,
      description: 'Tasks that run on it stop being able to start.',
      action: 'Remove',
    });
    if (!yes) return;
    try {
      await api('DELETE', `/me/accounts/${id}`);
      toast(`Removed the account ${label}`);
      accounts.reload();
    } catch (err) {
      toast.error(`Removing the account failed: ${message(err)}`);
    }
  };
  const setSecret = async (e: FormEvent) => {
    e.preventDefault();
    try {
      await api('PUT', `/me/secrets/${encodeURIComponent(secretName)}`, { value: secretValue });
      setSecretRefusal(undefined);
      setSecretValue('');
      toast(`Saved the secret ${secretName}`);
      secrets.reload();
    } catch (err) {
      setSecretRefusal(message(err));
    }
  };
  const deleteSecret = async (secret: string) => {
    const yes = await confirm({
      title: `Delete the secret ${secret}?`,
      description: 'Sessions started from now on no longer see it.',
      action: 'Delete',
    });
    if (!yes) return;
    try {
      await api('DELETE', `/me/secrets/${encodeURIComponent(secret)}`);
      toast(`Deleted the secret ${secret}`);
      secrets.reload();
    } catch (err) {
      toast.error(`Deleting the secret failed: ${message(err)}`);
    }
  };

  return (
    <Frame viewer={viewer.value}>
      <h2>Agent accounts</h2>
      {accounts.failure && <p className="notice">{accounts.failure}</p>}
      {accounts.value && accounts.value.accounts.length === 0 && (
        <p className="empty">No account connected.</p>
      )}
      {accounts.value && accounts.value.accounts.length > 0 && (
        <ul className="list-box">
          {accounts.value.accounts.map((a) => (
            <li key={a.id} className="list-row" data-account={a.id}>
              {a.name}{' '}
              <span className="muted">
                {a.agent} · {a.kind.replace('_', ' ')}
              </span>{' '}
              <Button size="sm" variant="outline" onClick={() => void removeAccount(a.id, a.name)}>
                Remove
              </Button>
            </li>
          ))}
        </ul>
      )}
      <form className="stacked-form" data-field="account" onSubmit={(e) => void connect(e)}>
        <Label htmlFor="account-agent">Agent</Label>
        <NativeSelect
          id="account-agent"
          name="agent"
          value={agent}
          onChange={(e) => setAgent(e.target.value)}
        >
          <NativeSelectOption value="claude-code">claude-code</NativeSelectOption>
          <NativeSelectOption value="codex">codex</NativeSelectOption>
        </NativeSelect>
        <Label htmlFor="account-kind">Kind</Label>
        <NativeSelect
          id="account-kind"
          name="kind"
          value={kind}
          onChange={(e) => setKind(e.target.value)}
        >
          <NativeSelectOption value="api_key">API key</NativeSelectOption>
          <NativeSelectOption value="subscription">Subscription</NativeSelectOption>
        </NativeSelect>
        <Label htmlFor="account-name">Name</Label>
        <Input
          id="account-name"
          name="name"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        <Label htmlFor="account-credential">Credential</Label>
        <Input
          id="account-credential"
          name="credential"
          type="password"
          autoComplete="off"
          aria-invalid={accountRefusal ? true : undefined}
          value={credential}
          onChange={(e) => setCredential(e.target.value)}
        />
        <Refusal text={accountRefusal} />
        <Button type="submit" size="sm">
          Connect
        </Button>
      </form>

      <h2>Secrets</h2>
      {secrets.value && secrets.value.secrets.length === 0 && <p className="empty">No secrets.</p>}
      {secrets.value && secrets.value.secrets.length > 0 && (
        <ul className="list-box">
          {secrets.value.secrets.map((s) => (
            <li key={s.name} className="list-row" data-secret={s.name}>
              {s.name} <span className="muted">set {s.updated_at}</span>{' '}
              <Button size="sm" variant="outline" onClick={() => void deleteSecret(s.name)}>
                Delete
              </Button>
            </li>
          ))}
        </ul>
      )}
      <form className="stacked-form" data-field="secret" onSubmit={(e) => void setSecret(e)}>
        <Label htmlFor="secret-name">Name</Label>
        <Input
          id="secret-name"
          name="name"
          value={secretName}
          placeholder="GH_TOKEN"
          onChange={(e) => setSecretName(e.target.value)}
        />
        <Label htmlFor="secret-value">Value</Label>
        <Input
          id="secret-value"
          name="value"
          type="password"
          autoComplete="off"
          aria-invalid={secretRefusal ? true : undefined}
          value={secretValue}
          onChange={(e) => setSecretValue(e.target.value)}
        />
        <Refusal text={secretRefusal} />
        <Button type="submit" size="sm">
          Set
        </Button>
      </form>

      <h2>Brief</h2>
      {brief.value && <BriefForm time={brief.value.time ?? ''} tz={brief.value.tz} />}
    </Frame>
  );
}

/** The time and zone the daily brief is sent at; no time turns it off. */
function BriefForm({ time: initialTime, tz: initialTz }: { time: string; tz: string }) {
  const [time, setTime] = useState(initialTime);
  const [tz, setTz] = useState(initialTz);
  const [refusal, setRefusal] = useState<string>();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    try {
      await api('PATCH', '/me/brief', { time: time === '' ? null : time, tz });
      setRefusal(undefined);
      toast('Saved: the brief');
    } catch (err) {
      setRefusal(message(err));
    }
  };
  return (
    <form className="stacked-form" data-field="brief" onSubmit={(e) => void save(e)}>
      <Label htmlFor="brief-time">Time (empty for none)</Label>
      <Input
        id="brief-time"
        name="time"
        type="time"
        value={time}
        onChange={(e) => setTime(e.target.value)}
      />
      <Label htmlFor="brief-tz">Time zone</Label>
      <Input
        id="brief-tz"
        name="tz"
        value={tz}
        aria-invalid={refusal ? true : undefined}
        onChange={(e) => setTz(e.target.value)}
      />
      <Refusal text={refusal} />
      <Button type="submit" size="sm">
        Save
      </Button>
    </form>
  );
}

/** The workspaces, each leading to its settings. */
export function WorkspaceList() {
  const viewer = useRead(readViewer, []);
  const list = useRead(
    () => api<{ workspaces: { name: string; state: string }[] }>('GET', '/workspaces'),
    [],
  );
  return (
    <Frame viewer={viewer.value}>
      <h2>Workspaces</h2>
      {list.failure && <p className="notice">{list.failure}</p>}
      {!list.value && !list.failure && <Spinner className="mx-auto" />}
      {list.value && list.value.workspaces.length === 0 && <p className="empty">No workspaces.</p>}
      {list.value && list.value.workspaces.length > 0 && (
        <ul className="list-box">
          {list.value.workspaces.map((w) => (
            <li key={w.name} className="list-row">
              <Link to={`/ui/settings/workspaces/${w.name}`}>{w.name}</Link>{' '}
              <Badge variant="secondary">{w.state}</Badge>
            </li>
          ))}
        </ul>
      )}
    </Frame>
  );
}

interface Model {
  model: string;
  provider?: string;
}

interface Workspace {
  name: string;
  state: string;
  health_command: string;
  health_timeout_s: number;
  image: string;
  paused: boolean;
  allowed_hosts: string[];
  models: Partial<Record<Role, Model>>;
  protected_paths: {
    id: string;
    glob: string;
    approver_id: string | null;
    block: boolean;
    origin: string;
  }[];
}

const ROLES = ['planner', 'implementer', 'reviewer'] as const;
type Role = (typeof ROLES)[number];

/** One role's model, saved as a field of its own. */
function ModelField({
  role,
  initial,
  onSave,
}: {
  role: Role;
  initial?: Model;
  onSave: (m: Model) => Promise<void>;
}) {
  const [model, setModel] = useState(initial?.model ?? '');
  const [provider, setProvider] = useState(initial?.provider ?? '');
  const [refusal, setRefusal] = useState<string>();
  const field = `models.${role}`;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    try {
      await onSave(provider.trim() === '' ? { model } : { model, provider });
      setRefusal(undefined);
      toast(`Saved: the ${role}'s model`);
    } catch (err) {
      setRefusal(message(err));
    }
  };
  return (
    <form className="stacked-form" data-field={field} onSubmit={(e) => void save(e)}>
      <Label htmlFor={`${field}-model`}>The {role}&apos;s model</Label>
      <Input
        id={`${field}-model`}
        name="model"
        value={model}
        aria-invalid={refusal ? true : undefined}
        onChange={(e) => setModel(e.target.value)}
      />
      <Label htmlFor={`${field}-provider`}>Provider (optional)</Label>
      <Input
        id={`${field}-provider`}
        name="provider"
        value={provider}
        onChange={(e) => setProvider(e.target.value)}
      />
      <Refusal text={refusal} />
      <Button type="submit" size="sm">
        Save
      </Button>
    </form>
  );
}

/** A workspace's settings: Admins change them a field at a time, members read them. */
export function WorkspaceSettings({ name }: { name: string }) {
  const confirm = useConfirm();
  const viewer = useRead(readViewer, []);
  const ws = useRead(
    () => api<Workspace>('GET', `/workspaces/${encodeURIComponent(name)}`),
    [name],
  );
  const [glob, setGlob] = useState('');
  const [approver, setApprover] = useState('');
  const [ruleRefusal, setRuleRefusal] = useState<string>();
  const [pauseRefusal, setPauseRefusal] = useState<string>();

  const patch = async (body: Record<string, unknown>) => {
    ws.setValue(await api<Workspace>('PATCH', `/workspaces/${encodeURIComponent(name)}`, body));
  };

  if (!ws.value || !viewer.value) {
    return (
      <Frame viewer={viewer.value}>
        {ws.failure ? <p className="notice">{ws.failure}</p> : <Spinner className="mx-auto" />}
      </Frame>
    );
  }
  const w = ws.value;
  const v = viewer.value;
  const nameOf = (id: string | null) => v.members.find((m) => m.id === id)?.username ?? id ?? '';

  const rules = (
    <>
      <h3>Protected paths</h3>
      {w.protected_paths.length === 0 ? (
        <p className="empty">No path is protected.</p>
      ) : (
        <ul className="list-box">
          {w.protected_paths.map((r) => (
            <li key={r.id} className="list-row" data-rule={r.glob}>
              {r.glob}{' '}
              <span className="muted">
                {r.block ? 'blocked' : `approved by ${nameOf(r.approver_id)}`} · {r.origin}
              </span>{' '}
              {v.admin && r.origin === 'outpost' && (
                <Button size="sm" variant="outline" onClick={() => void unprotect(r.glob)}>
                  Remove
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}
    </>
  );

  async function unprotect(g: string) {
    const yes = await confirm({
      title: `Remove the rule for ${g}?`,
      description: 'Changes to these paths land without an approval.',
      action: 'Remove',
    });
    if (!yes) return;
    try {
      await api('DELETE', `/workspaces/${encodeURIComponent(name)}/protected`, undefined, {
        glob: g,
      });
      toast(`Removed the rule for ${g}`);
      ws.reload();
    } catch (err) {
      toast.error(`Removing the rule failed: ${message(err)}`);
    }
  }

  if (!v.admin) {
    const models = ROLES.filter((r) => w.models[r]).map(
      (r) =>
        `${r}: ${w.models[r]!.model}${w.models[r]!.provider ? ` (${w.models[r]!.provider})` : ''}`,
    );
    return (
      <Frame viewer={v}>
        <h2>{w.name}</h2>
        <p className="muted">Only an Admin changes a workspace&apos;s settings.</p>
        <dl className="sections">
          <dt>Allowed hosts</dt>
          <dd>
            {w.allowed_hosts.length > 0 ? w.allowed_hosts.join(', ') : 'none beyond the defaults'}
          </dd>
          <dt>Models</dt>
          <dd>{models.length > 0 ? models.join('; ') : 'the defaults'}</dd>
          <dt>Health command</dt>
          <dd>{w.health_command}</dd>
          <dt>Health timeout</dt>
          <dd>{w.health_timeout_s} s</dd>
          <dt>Image</dt>
          <dd>{w.image}</dd>
          <dt>Paused</dt>
          <dd>{w.paused ? 'yes' : 'no'}</dd>
        </dl>
        {rules}
      </Frame>
    );
  }

  const togglePause = async (e: FormEvent) => {
    e.preventDefault();
    try {
      await patch({ paused: !w.paused });
      setPauseRefusal(undefined);
      toast(w.paused ? `Resumed ${w.name}` : `Paused ${w.name}`);
    } catch (err) {
      setPauseRefusal(message(err));
    }
  };
  const protect = async (e: FormEvent) => {
    e.preventDefault();
    const body = approver === '' ? { glob, block: true } : { glob, approver };
    try {
      await api('POST', `/workspaces/${encodeURIComponent(name)}/protected`, body);
      setRuleRefusal(undefined);
      setGlob('');
      toast(`Protected ${glob}`);
      ws.reload();
    } catch (err) {
      setRuleRefusal(message(err));
    }
  };

  return (
    <Frame viewer={v}>
      <h2>{w.name}</h2>
      <Field
        field="allowed_hosts"
        label="Allowed hosts"
        hint="pypi.org, *.example.com"
        initial={w.allowed_hosts.join(', ')}
        onSave={(value) =>
          patch({
            allowed_hosts: value
              .split(',')
              .map((h) => h.trim())
              .filter((h) => h !== ''),
          })
        }
      />
      {ROLES.map((r) => (
        <ModelField
          key={r}
          role={r}
          initial={w.models[r]}
          onSave={(m) => patch({ models: { [r]: m } })}
        />
      ))}
      <Field
        field="health_command"
        label="Health command"
        initial={w.health_command}
        onSave={(value) => patch({ health_command: value })}
      />
      <Field
        field="health_timeout_s"
        label="Health timeout (seconds)"
        type="number"
        initial={String(w.health_timeout_s)}
        onSave={(value) => patch({ health_timeout_s: Number(value) })}
      />
      <Field
        field="image"
        label="Image"
        initial={w.image}
        onSave={(value) => patch({ image: value })}
      />
      <form className="stacked-form" data-field="paused" onSubmit={(e) => void togglePause(e)}>
        <Label>Sessions</Label>
        <p className="muted">
          {w.paused ? 'Paused: no session starts.' : 'Running: sessions start as they are due.'}
        </p>
        <Refusal text={pauseRefusal} />
        <Button type="submit" size="sm" variant="outline">
          {w.paused ? 'Resume' : 'Pause'}
        </Button>
      </form>
      {rules}
      <form className="stacked-form" data-field="protected" onSubmit={(e) => void protect(e)}>
        <Label htmlFor="rule-glob">Protect a path</Label>
        <Input
          id="rule-glob"
          name="glob"
          placeholder="docs/**"
          value={glob}
          aria-invalid={ruleRefusal ? true : undefined}
          onChange={(e) => setGlob(e.target.value)}
        />
        <Label htmlFor="rule-approver">Approved by</Label>
        <NativeSelect
          id="rule-approver"
          name="approver"
          value={approver}
          onChange={(e) => setApprover(e.target.value)}
        >
          <NativeSelectOption value="">Nobody: block changes</NativeSelectOption>
          {v.members.map((m) => (
            <NativeSelectOption key={m.id} value={m.id}>
              {m.username}
            </NativeSelectOption>
          ))}
        </NativeSelect>
        <Refusal text={ruleRefusal} />
        <Button type="submit" size="sm">
          Protect
        </Button>
      </form>
    </Frame>
  );
}

/**
 * A member's role, changed by a request of its own: the choice shows at
 * once and goes back to the member's role when the change is refused.
 */
function RoleSelect({
  member,
  onChange,
}: {
  member: Member;
  onChange: (m: Member, role: string) => Promise<boolean>;
}) {
  const [role, setRole] = useState<string>(member.role);
  const change = async (next: string) => {
    setRole(next);
    if (!(await onChange(member, next))) setRole(member.role);
  };
  return (
    <NativeSelect
      name="role"
      aria-label={`${member.username}'s role`}
      value={role}
      onChange={(e) => void change(e.target.value)}
    >
      <NativeSelectOption value="member">member</NativeSelectOption>
      <NativeSelectOption value="admin">admin</NativeSelectOption>
    </NativeSelect>
  );
}

/** The team: its members and, for Admins, their roles and the invites. */
export function TeamSettings() {
  const confirm = useConfirm();
  const viewer = useRead(readViewer, []);
  const invites = useRead(async () => {
    const v = await readViewer();
    return v.admin
      ? api<{ id: string; role: string; expires_at: string }[]>('GET', '/team/invites')
      : [];
  }, []);
  const [inviteRole, setInviteRole] = useState('member');
  const [link, setLink] = useState<string>();
  const [inviteRefusal, setInviteRefusal] = useState<string>();
  const [roleRefusals, setRoleRefusals] = useState<Record<string, string>>({});

  if (!viewer.value) {
    return (
      <Frame>
        {viewer.failure ? (
          <p className="notice">{viewer.failure}</p>
        ) : (
          <Spinner className="mx-auto" />
        )}
      </Frame>
    );
  }
  const v = viewer.value;

  const createInvite = async (e: FormEvent) => {
    e.preventDefault();
    try {
      const created = await api<{ url: string }>('POST', '/team/invites', { role: inviteRole });
      setInviteRefusal(undefined);
      setLink(created.url);
      toast('Invite created');
      invites.reload();
    } catch (err) {
      setInviteRefusal(message(err));
    }
  };
  const revoke = async (id: string) => {
    const yes = await confirm({
      title: 'Revoke the invite?',
      description: 'Its link stops working.',
      action: 'Revoke',
    });
    if (!yes) return;
    try {
      await api('DELETE', `/team/invites/${id}`);
      toast('Invite revoked');
      invites.reload();
    } catch (err) {
      toast.error(`Revoking failed: ${message(err)}`);
    }
  };
  const setRole = async (m: Member, role: string) => {
    try {
      const answer = await api<Member>('PATCH', `/team/members/${m.id}`, { role });
      setRoleRefusals((r) => ({ ...r, [m.id]: '' }));
      toast(`${answer.username} is now ${answer.role}`);
      viewer.reload();
      return true;
    } catch (err) {
      setRoleRefusals((r) => ({ ...r, [m.id]: message(err) }));
      return false;
    }
  };
  const remove = async (m: Member) => {
    const yes = await confirm({
      title: `Remove ${m.username} from the team?`,
      description: 'Their tasks stay; they can no longer sign in to the team.',
      action: 'Remove',
    });
    if (!yes) return;
    try {
      await api('DELETE', `/team/members/${m.id}`);
      toast(`Removed ${m.username}`);
      viewer.reload();
    } catch (err) {
      toast.error(`Removing ${m.username} failed: ${message(err)}`);
    }
  };

  return (
    <Frame viewer={v}>
      <h2>Members</h2>
      <ul className="list-box">
        {v.members.map((m) => (
          <li key={m.id} className="list-row" data-member={m.id}>
            {m.username} <span className="muted">{m.email}</span>{' '}
            {v.admin ? (
              <>
                <RoleSelect key={m.role} member={m} onChange={setRole} />{' '}
                {m.id !== v.id && (
                  <Button size="sm" variant="outline" onClick={() => void remove(m)}>
                    Remove
                  </Button>
                )}
                <Refusal text={roleRefusals[m.id] || undefined} />
              </>
            ) : (
              <Badge variant="secondary">{m.role}</Badge>
            )}
          </li>
        ))}
      </ul>
      {v.admin && (
        <>
          <h2>Invites</h2>
          {invites.value && invites.value.length > 0 && (
            <ul className="list-box">
              {invites.value.map((i) => (
                <li key={i.id} className="list-row" data-invite={i.id}>
                  {i.role} <span className="muted">expires {i.expires_at}</span>{' '}
                  <Button size="sm" variant="outline" onClick={() => void revoke(i.id)}>
                    Revoke
                  </Button>
                </li>
              ))}
            </ul>
          )}
          <form className="stacked-form" data-field="invite" onSubmit={(e) => void createInvite(e)}>
            <Label htmlFor="invite-role">Invite as</Label>
            <NativeSelect
              id="invite-role"
              name="invite-role"
              value={inviteRole}
              onChange={(e) => setInviteRole(e.target.value)}
            >
              <NativeSelectOption value="member">member</NativeSelectOption>
              <NativeSelectOption value="admin">admin</NativeSelectOption>
            </NativeSelect>
            <Refusal text={inviteRefusal} />
            <Button type="submit" size="sm">
              Create invite
            </Button>
            {link && (
              <>
                <p className="muted">Send this link; it is shown once.</p>
                <code className="secret">{link}</code>
              </>
            )}
          </form>
        </>
      )}
    </Frame>
  );
}

interface AuditEntry {
  id: number;
  at: string;
  actor: { kind: string; id: string };
  action: string;
  subject: unknown;
}

/** A datetime-local value as RFC 3339, undefined for none. */
const instant = (local: string) => (local === '' ? undefined : new Date(local).toISOString());

/** The team's audit log, newest first, filtered and paged as the API offers. */
export function AuditLog() {
  const viewer = useRead(readViewer, []);
  const [action, setAction] = useState('');
  const [actor, setActor] = useState('');
  const [since, setSince] = useState('');
  const [until, setUntil] = useState('');
  const [query, setQuery] = useState<Record<string, string | undefined>>({});
  const [entries, setEntries] = useState<AuditEntry[]>();
  const [next, setNext] = useState<number | null>(null);
  const [failure, setFailure] = useState<string>();
  // The query the list shows, and whether More is asking: a page asked for
  // under another query is dropped, and More asks once at a time.
  const shown = useRef(query);
  const asking = useRef(false);

  useEffect(() => {
    let live = true;
    shown.current = query;
    api<{ entries: AuditEntry[]; next_before: number | null }>(
      'GET',
      '/team/audit',
      undefined,
      query,
    ).then(
      (page) => {
        if (!live) return;
        setEntries(page.entries);
        setNext(page.next_before);
        setFailure(undefined);
      },
      (e: unknown) => live && setFailure(message(e)),
    );
    return () => {
      live = false;
    };
  }, [query]);

  const filter = (e: FormEvent) => {
    e.preventDefault();
    const q: Record<string, string | undefined> = {};
    if (action.trim() !== '') q.action = action.trim();
    if (actor !== '') q.actor = actor;
    q.since = instant(since);
    q.until = instant(until);
    setQuery(q);
  };
  const more = async () => {
    if (next === null || asking.current) return;
    asking.current = true;
    const asked = query;
    try {
      const page = await api<{ entries: AuditEntry[]; next_before: number | null }>(
        'GET',
        '/team/audit',
        undefined,
        { ...asked, before: next },
      );
      if (shown.current !== asked) return;
      setEntries((old) => [...(old ?? []), ...page.entries]);
      setNext(page.next_before);
    } catch (err) {
      if (shown.current === asked) setFailure(message(err));
    } finally {
      asking.current = false;
    }
  };

  const v = viewer.value;
  if (v && !v.admin) {
    return (
      <Frame viewer={v}>
        <p className="muted">Only an Admin reads the team&apos;s log.</p>
      </Frame>
    );
  }
  const nameOf = (id: string) => v?.members.find((m) => m.id === id)?.username ?? id;
  return (
    <Frame viewer={v}>
      <h2>Audit log</h2>
      <form className="inline-form" data-field="audit" onSubmit={filter}>
        <Label htmlFor="audit-action">Action</Label>
        <Input
          id="audit-action"
          name="action"
          placeholder="task.reassign"
          value={action}
          onChange={(e) => setAction(e.target.value)}
        />
        <Label htmlFor="audit-actor">Actor</Label>
        <NativeSelect
          id="audit-actor"
          name="actor"
          value={actor}
          onChange={(e) => setActor(e.target.value)}
        >
          <NativeSelectOption value="">Anyone</NativeSelectOption>
          {(v?.members ?? []).map((m) => (
            <NativeSelectOption key={m.id} value={m.id}>
              {m.username}
            </NativeSelectOption>
          ))}
        </NativeSelect>
        <Label htmlFor="audit-since">Since</Label>
        <Input
          id="audit-since"
          name="since"
          type="datetime-local"
          value={since}
          onChange={(e) => setSince(e.target.value)}
        />
        <Label htmlFor="audit-until">Until</Label>
        <Input
          id="audit-until"
          name="until"
          type="datetime-local"
          value={until}
          onChange={(e) => setUntil(e.target.value)}
        />
        <Button type="submit" size="sm">
          Filter
        </Button>
        <Refusal text={failure} />
      </form>
      {!entries && !failure && <Spinner className="mx-auto" />}
      {entries && entries.length === 0 && <p className="empty">No entries.</p>}
      {entries && entries.length > 0 && (
        <ol className="list-box">
          {entries.map((e) => (
            <li key={e.id} className="list-row" data-entry={e.id}>
              <span className="muted">{e.at}</span> {e.action}{' '}
              <span className="muted">
                by {e.actor.kind === 'admin_token' ? 'the admin token' : nameOf(e.actor.id)}
              </span>
            </li>
          ))}
        </ol>
      )}
      {next !== null && (
        <div className="actions">
          <Button size="sm" variant="outline" onClick={() => void more()}>
            More
          </Button>
        </div>
      )}
    </Frame>
  );
}
