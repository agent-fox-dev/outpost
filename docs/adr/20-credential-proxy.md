# Credential proxy: decisions the code follows

Package `20_credential_proxy`. Each entry is a rule the code follows
where the specification said something else or nothing, with where it
lives.

## Interception

- The interception is part of the permission modes' egress proxy: a
  `CONNECT` passes that proxy's credential and host checks first, and
  only then does a bound host on port 443 go to the Interceptor.
  (`internal/guard/proxy.go`, `Proxy.intercept`)
- Substitution reads every header that some binding reads a credential
  from (`Authorization`, `X-Api-Key`, `X-Goog-Api-Key`, `Private-Token`)
  at every bound host. It refuses a placeholder there unless that
  variable is bound to the host in that header. So an Anthropic
  placeholder in `x-api-key` sent to `api.github.com` is refused, where
  the criterion's wording alone would have forwarded it, since no GitHub
  binding reads `x-api-key`. (`intercept.Substitute`)
- The CA is valid for ten calendar years (`AddDate(10, 0, 0)`). A host's
  leaf certificate is valid for 30 days, is cached, and is made again a
  day before it ends. (`internal/intercept/ca.go`)
- A task's git push through the interception is checked ref by ref
  before it is forwarded (`Interceptor.Pushes`, the egress proxy's
  `CheckPush`), as `09-permission-modes.md` records under "Classifying
  calls". An item session's connections, which run in full, check none.
  (`internal/intercept/push.go`; issue #16)
- The step the spec names `Options.Log` is the server's existing
  `Options.Logger`. (`internal/server/server.go`, `startGuard`)

## The Source

- `Runner.Credential` answers nothing for a failed or archived task.
  Otherwise it answers:
  - a `REVIEWER_` name with the owner's latest claude-code credential,
    and only for the variable of that account's kind;
  - `CODEX_ACCESS_TOKEN` with the current access token of the Codex
    login the session's agent runs on;
  - the agent's credential variables (`agent.CredentialVars`) with the
    opened credential of the account the session's current run is on;
  - any other name with the secret the session was given.

  (`internal/tasks/runner.go`)
- `guard` imports `tasks`, so the runner reads the reviewer's account
  itself, with the reviewer's own query (`tasks.ReviewerKind`). The
  reviewer gets the proxy and CA variables through `Reviewer.Env`, which
  the server sets to `Runner.OutpostEnv`. (`internal/guard/review.go`,
  `internal/server/server.go`)
- A Codex run's switch of account is recorded under the runner's lock,
  because the Source reads the run's account under it. (`Runner.agentFor`)

## The session

- The CA files are written in `enterSession`, after the session token
  and the branch, before the secrets are read and before any script
  runs. (`Runner.installCA`)
- `.agents/resume`, the agent, the services and the terminal get the
  proxy and CA variables. Provider secrets reach all four as their
  placeholders (`withPlaceholders`), the terminal included, because it
  gets the session's environment. `.agents/setup` and the clone get
  neither. (`internal/tasks/scripts.go`, `runner.go`)
- The session keeps the given secrets' values, which the Source answers
  with. Only the environment handed to the execs carries the
  placeholders. (`Runner.enterSession`, `Runner.sessionEnv`)
- The driver gets `Session.Credential` as the placeholder of the first
  credential variable, or, for a Codex subscription, the container's
  `auth.json`. The opened credential never reaches the agent package.
  A runner built without `CodexLogins` still gives a Codex subscription
  `ContainerAuthJSON`, made from the stored login as it is.
  (`Runner.sessionCredential`, `Runner.codexCredential`)
- `tasks.Options.ProxyCA`, `CABundlePaths` and `CodexLogins` sit in
  `internal/tasks/tasks.go` beside the runner's other options.

## Codex's ChatGPT login

- `CodexLogins.Client` sends no proxy of its own. It dials as the egress
  proxy does (`EgressDial`, else `DialUpstream`) and trusts
  `UpstreamRoots`. (`internal/server/server.go`, `codexLogins`)
- A failed refresh's reason names the endpoint's status, the timeout, or
  that the endpoint could not be reached, never the request.
  (`internal/accounts/codexlogin.go`)
- The once-an-hour limit on the refresh notice is per task, and is kept
  in the runner. The start and the Source share it.
  (`Runner.refreshNotice`)
