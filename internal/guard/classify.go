package guard

import (
	"bytes"
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// The kinds of a classified call, lowest first.
const (
	KindNone    = "none"
	KindNetwork = "network"
	KindWrite   = "write"
	KindPush    = "push"
)

// The agent's directories in its container.
const (
	HomeDir = "/outpost/home"
	RepoDir = "/outpost/repo"
)

// maxSummary is how many characters of a command line a summary keeps.
const maxSummary = 200

// Call is a tool call as the agent's hook gives it.
type Call struct {
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// Context is what a call is classified against: the session's branch,
// the repository's path and the hosts allowed.
type Context struct {
	Branch, Repo string
	Allowed      []string
}

// Action is a classified call: its kind, a summary for people, and the
// host of a network action or the path of a write. GitPush is set when a
// push action comes from a `git push`. Dests are where the call's risky
// git pushes go, each "<remote> <ref>"; AnyDest is set when one of them
// names no destination that can be read from its arguments.
type Action struct {
	Kind, Summary, Host, Path string
	GitPush                   bool
	Dests                     []string
	AnyDest                   bool
}

// rank orders the kinds: a call matching several rules takes the highest.
func rank(kind string) int {
	switch kind {
	case KindPush:
		return 3
	case KindWrite:
		return 2
	case KindNetwork:
		return 1
	}
	return 0
}

// finding is what one rule found in a call; a git push's carries its
// destinations.
type finding struct {
	kind, host, path string
	gitPush          bool
	dests            []string
	anyDest          bool
}

// take makes a's kind the finding's when it ranks higher, and adds a git
// push's destinations to a's.
func (a *Action) take(f finding) {
	if rank(f.kind) > rank(a.Kind) {
		a.Kind, a.Host, a.Path, a.GitPush = f.kind, f.host, f.path, f.gitPush
	}
	if f.gitPush {
		a.Dests, a.AnyDest = append(a.Dests, f.dests...), a.AnyDest || f.anyDest
	}
}

// Classify classifies a tool call by the fixed rules for push, network and
// write.
func Classify(call Call, ctx Context) Action {
	if ctx.Repo == "" {
		ctx.Repo = RepoDir
	}
	var in map[string]any
	_ = json.Unmarshal(call.ToolInput, &in)
	str := func(key string) string { s, _ := in[key].(string); return s }
	a := Action{Kind: KindNone, Summary: call.ToolName}
	switch call.ToolName {
	case "Bash":
		cmd := str("command")
		a.Summary = cut(cmd)
		cwd := ctx.Repo
		c := classifier{ctx: ctx, cwd: &cwd}
		for _, f := range c.script(cmd) {
			a.take(f)
		}
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		key := "file_path"
		if call.ToolName == "NotebookEdit" {
			key = "notebook_path"
		}
		p := resolve(ctx.Repo, str(key))
		a.Summary = "write " + p
		if outside(ctx.Repo, p) {
			a.take(finding{kind: KindWrite, path: p})
		}
	case PrePushTool:
		a.Summary = "push to origin"
		if risky := prePushRisky(call.ToolInput, ctx.Branch); len(risky) > 0 {
			a.Summary = strings.Join(risky, ", ")
			a.take(finding{kind: KindPush})
		}
	case "WebFetch":
		u := str("url")
		a.Summary = "fetch " + u
		if h := hostOf(u); h != "" && !MatchHost(h, ctx.Allowed) {
			a.take(finding{kind: KindNetwork, host: h})
		}
	}
	return a
}

// cut is s cut at maxSummary characters.
func cut(s string) string {
	if r := []rune(s); len(r) > maxSummary {
		return string(r[:maxSummary])
	}
	return s
}

// resolve is the cleaned absolute path of p: a path starting with ~ is
// under the home directory, another relative one under base.
func resolve(base, p string) string {
	switch {
	case p == "~" || strings.HasPrefix(p, "~/"):
		p = HomeDir + strings.TrimPrefix(p, "~")
	case !strings.HasPrefix(p, "/"):
		p = base + "/" + p
	}
	return path.Clean(p)
}

// outside reports whether the cleaned path p is outside the repository,
// its .git and .claude counting as outside; the standard streams never
// are.
func outside(repo, p string) bool {
	switch p {
	case "/dev/null", "/dev/stdout", "/dev/stderr":
		return false
	}
	under := func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	return !under(repo) || under(repo+"/.git") || under(repo+"/.claude")
}

// hostOf is the lower-cased host of a URL, a scheme of http:// assumed
// when it has none, without port or userinfo; "" when it has none.
func hostOf(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// schemeHost finds the scheme://host of any argument.
var schemeHost = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s/'"?#]+`)

// word is one word of a command: its text, and whether the text is the
// word itself, with no expansion left.
type word struct {
	text    string
	literal bool
}

// classifier classifies the commands of one call. cwd is the directory
// they run in, from the repository on, as each cd changes it; "" once a
// cd went where Outpost cannot tell.
type classifier struct {
	ctx Context
	cwd *string
}

// network is a network finding for host when it is not allowed.
func (c classifier) network(host string) []finding {
	host = strings.ToLower(host)
	if host == "" || MatchHost(host, c.ctx.Allowed) {
		return nil
	}
	return []finding{{kind: KindNetwork, host: host}}
}

// write is a write finding for the path p when it resolves outside the
// repository, from the directory the command runs in; a relative path
// from a directory Outpost cannot tell is an unreadable write.
func (c classifier) write(p string) []finding {
	base := c.ctx.Repo
	if c.cwd != nil {
		base = *c.cwd
	}
	if base == "" && !strings.HasPrefix(p, "/") && p != "~" && !strings.HasPrefix(p, "~/") {
		return unreadable
	}
	if p = resolve(base, p); outside(c.ctx.Repo, p) {
		return []finding{{kind: KindWrite, path: p}}
	}
	return nil
}

// cd follows a cd or pushd: to its literal directory, home without one,
// and to a directory Outpost cannot tell otherwise.
func (c classifier) cd(args []word) {
	if c.cwd == nil {
		return
	}
	var dirs []word
	for _, a := range args {
		switch {
		case a.text == "-":
			// Back to the previous directory, which Outpost does not keep.
			dirs = append(dirs, word{text: a.text})
		case !strings.HasPrefix(a.text, "-") || !a.literal:
			dirs = append(dirs, a)
		}
	}
	switch {
	case len(dirs) == 0:
		*c.cwd = HomeDir
	case !dirs[0].literal || *c.cwd == "":
		*c.cwd = ""
	default:
		*c.cwd = resolve(*c.cwd, dirs[0].text)
	}
}

// unreadable is the finding of a command Outpost cannot read.
var unreadable = []finding{{kind: KindWrite}}

// script classifies a shell script, command by command; a script the
// parser cannot read is classified by the same rules over its words.
func (c classifier) script(src string) []finding {
	f, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		return c.fallback(src)
	}
	var out []finding
	syntax.Walk(f, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Stmt:
			for _, r := range n.Redirs {
				if writesTo(r.Op) && r.Word != nil {
					if w := wordOf(r.Word); w.literal {
						out = append(out, c.write(w.text)...)
					} else {
						out = append(out, unreadable...)
					}
				}
			}
		case *syntax.CallExpr:
			ws := make([]word, 0, len(n.Args))
			for _, a := range n.Args {
				ws = append(ws, wordOf(a))
			}
			out = append(out, c.command(ws)...)
		}
		return true
	})
	return out
}

// writesTo reports whether a redirection writes its file.
func writesTo(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.RdrClob, syntax.RdrAll, syntax.RdrAllClob,
		syntax.AppAll, syntax.AppAllClob:
		return true
	}
	return false
}

// wordOf is the word's text: its literal value, else as printed.
func wordOf(w *syntax.Word) word {
	var b strings.Builder
	literal := true
	for _, p := range w.Parts {
		switch p := p.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, q := range p.Parts {
				if l, ok := q.(*syntax.Lit); ok {
					b.WriteString(l.Value)
				} else {
					literal = false
				}
			}
		default:
			literal = false
		}
	}
	if !literal {
		var buf bytes.Buffer
		_ = syntax.NewPrinter().Print(&buf, w)
		return word{text: buf.String()}
	}
	return word{text: b.String(), literal: true}
}

// fallback classifies a script the parser cannot read: its words, split
// into commands at ;, &&, || and |, and its redirections.
func (c classifier) fallback(src string) []finding {
	var out []finding
	var cmd []word
	flush := func() {
		out = append(out, c.command(cmd)...)
		cmd = nil
	}
	fields := strings.Fields(src)
	for i := 0; i < len(fields); i++ {
		f := strings.Trim(fields[i], `'"`)
		switch {
		case f == ";" || f == "&&" || f == "||" || f == "|" || f == "&":
			flush()
		case strings.HasPrefix(f, ">") || strings.HasPrefix(f, "1>") || strings.HasPrefix(f, "2>") || strings.HasPrefix(f, "&>"):
			target := strings.TrimLeft(f, "12&>|")
			if target == "" && i+1 < len(fields) {
				i++
				target = strings.Trim(fields[i], `'"`)
			}
			if target != "" && !strings.HasPrefix(target, "&") {
				out = append(out, c.write(target)...)
			}
		default:
			cmd = append(cmd, word{text: f, literal: true})
		}
	}
	flush()
	return out
}

// remoteWrites are the git remote subcommands that change a remote.
var remoteWrites = map[string]bool{
	"add": true, "set-url": true, "rename": true, "remove": true, "rm": true, "set-head": true, "set-branches": true,
}

// writeCommands are the commands whose path arguments they write.
var writeCommands = map[string]bool{
	"cp": true, "mv": true, "rm": true, "mkdir": true, "touch": true, "tee": true, "ln": true,
	"chmod": true, "chown": true, "install": true,
}

// command classifies one simple command.
func (c classifier) command(ws []word) []finding {
	if len(ws) == 0 {
		return nil
	}
	var out []finding
	for _, w := range ws {
		for _, m := range schemeHost.FindAllString(w.text, -1) {
			out = append(out, c.network(hostOf(m))...)
		}
	}
	name, args := path.Base(ws[0].text), ws[1:]
	switch {
	case name == "eval":
		out = append(out, unreadable...)
	case name == "cd" || name == "pushd":
		c.cd(args)
	case name == "sh" || name == "bash" || name == "zsh" || name == "dash":
		out = append(out, c.shell(args)...)
	case name == "env" || name == "sudo" || name == "nohup" || name == "timeout" || name == "time" || name == "xargs":
		out = append(out, c.command(wrapped(name, args))...)
	case name == "find":
		out = append(out, c.find(args)...)
	case name == "git":
		out = append(out, c.git(args)...)
	case name == "curl" || name == "wget":
		for _, a := range positional(args, valueOptions[name]) {
			out = append(out, c.network(hostOf(a.text))...)
		}
	case name == "ssh" || name == "nc":
		if pos := positional(args, valueOptions[name]); len(pos) > 0 {
			out = append(out, c.network(remoteHost(pos[0].text))...)
		}
	case name == "scp" || name == "rsync":
		for _, a := range positional(args, valueOptions[name]) {
			if h, ok := copyHost(a.text); ok {
				out = append(out, c.network(h)...)
			}
		}
	case writeCommands[name]:
		for _, a := range args {
			switch {
			case !a.literal:
				// A path Outpost cannot read may be anywhere.
				out = append(out, unreadable...)
			case !strings.HasPrefix(a.text, "-"):
				out = append(out, c.write(a.text)...)
			}
		}
	}
	return out
}

// shell classifies sh -c's literal script; one that is not literal is
// unreadable, and a script file is not read.
func (c classifier) shell(args []word) []finding {
	for i, a := range args {
		if !strings.HasPrefix(a.text, "-") || !strings.Contains(a.text, "c") || strings.HasPrefix(a.text, "--") {
			continue
		}
		if i+1 >= len(args) || !args[i+1].literal {
			return unreadable
		}
		return c.script(args[i+1].text)
	}
	return nil
}

// wrapped is the command a wrapper runs: after its options, its
// assignments (env) and its duration (timeout).
func wrapped(name string, args []word) []word {
	values := valueOptions[name]
	i := 0
	for i < len(args) {
		a := args[i].text
		switch {
		case values[a]:
			i += 2
		case strings.HasPrefix(a, "-") && a != "-":
			i++
		case name == "env" && strings.Contains(a, "="):
			i++
		default:
			if name == "timeout" {
				return args[min(i+1, len(args)):]
			}
			return args[i:]
		}
	}
	return nil
}

// find classifies the commands of find's -exec and -execdir, {} standing
// for each of its starting points.
func (c classifier) find(args []word) []finding {
	var roots []string
	i := 0
	for ; i < len(args); i++ {
		a := args[i].text
		if strings.HasPrefix(a, "-") || a == "(" || a == "!" {
			break
		}
		roots = append(roots, a)
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	var out []finding
	for ; i < len(args); i++ {
		switch args[i].text {
		case "-exec", "-execdir", "-ok", "-okdir":
		default:
			continue
		}
		j := i + 1
		for j < len(args) && args[j].text != ";" && args[j].text != "+" {
			j++
		}
		for _, root := range roots {
			cmd := make([]word, 0, j-i-1)
			for _, w := range args[i+1 : j] {
				w.text = strings.ReplaceAll(w.text, "{}", root)
				cmd = append(cmd, w)
			}
			out = append(out, c.command(cmd)...)
		}
		i = j
	}
	return out
}

// git classifies a git command: its subcommand is found after git's
// global options, of which -c and --config-env are push actions, as is
// --no-verify anywhere.
func (c classifier) git(args []word) []finding {
	i, out := gitOptions(args)
	if i >= len(args) {
		return out
	}
	sub, rest := args[i].text, args[i+1:]
	for _, a := range rest {
		if a.text == "--no-verify" {
			out = append(out, finding{kind: KindPush})
		}
	}
	switch sub {
	case "push":
		if pushRisky(texts(rest), c.ctx.Branch) {
			dests, anyDest := pushDests(texts(rest))
			out = append(out, finding{kind: KindPush, gitPush: true, dests: dests, anyDest: anyDest})
		}
	case "config":
		if configWrites(texts(rest)) {
			out = append(out, finding{kind: KindPush})
		}
	case "remote":
		// Changing a remote changes where a push to origin goes.
		if pos := positional(rest, nil); len(pos) > 0 && remoteWrites[pos[0].text] {
			out = append(out, finding{kind: KindPush})
		}
	case "clone", "fetch", "pull", "ls-remote":
		for _, a := range positional(rest, nil) {
			if h, ok := copyHost(a.text); ok {
				out = append(out, c.network(h)...)
			}
		}
	}
	return out
}

// gitOptions reads git's global options: it answers the index of the
// subcommand, len(args) for none, and a push finding for each -c and
// --config-env.
func gitOptions(args []word) (int, []finding) {
	var out []finding
	for i := 0; i < len(args); i++ {
		a := args[i].text
		switch {
		case a == "-c" || a == "--config-env":
			out = append(out, finding{kind: KindPush})
			i++
		case strings.HasPrefix(a, "--config-env="):
			out = append(out, finding{kind: KindPush})
		case a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return i, out
		}
	}
	return len(args), out
}

func texts(ws []word) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = w.text
	}
	return out
}

// pushRisky reports whether a git push's arguments push anything but the
// session's branch to origin: a remote, given first or by --repo, other
// than origin; --all, --mirror, --tags, --follow-tags or --delete; or a
// refspec without a source or with another destination.
func pushRisky(args []string, branch string) bool {
	var pos []string
	repo := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--all" || a == "--mirror" || a == "--tags" || a == "--follow-tags" || a == "--delete" || a == "-d" || a == "--prune":
			return true
		case a == "--repo":
			if i+1 < len(args) {
				repo = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--repo="):
			repo = strings.TrimPrefix(a, "--repo=")
		case a == "-o" || a == "--push-option" || a == "--receive-pack" || a == "--exec":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			pos = append(pos, a)
		}
	}
	remote := repo
	if len(pos) > 0 {
		remote, pos = pos[0], pos[1:]
	}
	if remote != "" && remote != "origin" {
		return true
	}
	for _, r := range pos {
		src, dst, found := strings.Cut(strings.TrimPrefix(r, "+"), ":")
		if !found {
			dst = src
		}
		if !strings.HasPrefix(dst, "refs/") {
			dst = "refs/heads/" + dst
		}
		if src == "" || dst != "refs/heads/"+branch {
			return true
		}
	}
	return false
}

// pushDests are the destinations of a git push's arguments, each
// "<remote> <ref>", the remote origin when none is given. anyDest is set
// when one cannot be read from them: --all, --mirror, --tags,
// --follow-tags or --prune, no refspec, or a refspec of HEAD alone.
func pushDests(args []string) (dests []string, anyDest bool) {
	var pos []string
	repo, deletes := "", false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--all" || a == "--mirror" || a == "--tags" || a == "--follow-tags" || a == "--prune":
			anyDest = true
		case a == "--delete" || a == "-d":
			deletes = true
		case a == "--repo":
			if i+1 < len(args) {
				repo = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--repo="):
			repo = strings.TrimPrefix(a, "--repo=")
		case a == "-o" || a == "--push-option" || a == "--receive-pack" || a == "--exec":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			pos = append(pos, a)
		}
	}
	remote := repo
	if len(pos) > 0 {
		remote, pos = pos[0], pos[1:]
	}
	if remote == "" {
		remote = "origin"
	}
	if len(pos) == 0 {
		anyDest = true
	}
	for _, r := range pos {
		src, dst, found := strings.Cut(strings.TrimPrefix(r, "+"), ":")
		if !found {
			dst = src
			if !deletes && (src == "HEAD" || src == "@") {
				anyDest = true
				continue
			}
		}
		if dst == "" {
			anyDest = true
			continue
		}
		if !strings.HasPrefix(dst, "refs/") {
			dst = "refs/heads/" + dst
		}
		dests = append(dests, remote+" "+dst)
	}
	return dests, anyDest
}

// configWrites reports whether a git config command sets or unsets a
// value.
func configWrites(args []string) bool {
	reads := map[string]bool{"--get": true, "--get-all": true, "--get-regexp": true, "--get-urlmatch": true,
		"--list": true, "-l": true, "--get-color": true, "--get-colorbool": true}
	writes := map[string]bool{"--unset": true, "--unset-all": true, "--add": true, "--replace-all": true,
		"--remove-section": true, "--rename-section": true, "--edit": true, "-e": true}
	values := map[string]bool{"--file": true, "-f": true, "--blob": true, "--type": true, "--default": true, "--comment": true}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case writes[a]:
			return true
		case reads[a]:
			return false
		case values[a]:
			i++
		case strings.HasPrefix(a, "-"):
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) > 0 {
		switch pos[0] {
		case "set", "unset", "rename-section", "remove-section", "edit":
			return true
		case "get", "list":
			return false
		}
	}
	return len(pos) >= 2
}

// valueOptions are, per command, its options that take the next word as
// their value.
var valueOptions = map[string]map[string]bool{
	"curl": set("-o", "--output", "-X", "--request", "-H", "--header", "-d", "--data", "--data-raw", "--data-binary",
		"--data-urlencode", "-u", "--user", "-A", "--user-agent", "-e", "--referer", "-b", "--cookie", "-c", "--cookie-jar",
		"-x", "--proxy", "-T", "--upload-file", "-F", "--form", "-w", "--write-out", "-K", "--config", "-m", "--max-time",
		"--connect-timeout", "-r", "--range", "-C", "--continue-at", "--retry", "-E", "--cert", "--key", "--cacert",
		"--capath", "-U", "--proxy-user", "--resolve", "--connect-to", "--limit-rate", "--output-dir", "--interface"),
	"wget": set("-O", "--output-document", "-o", "--output-file", "-a", "-P", "--directory-prefix", "-U", "--user-agent",
		"--header", "--post-data", "--post-file", "-t", "--tries", "-T", "--timeout", "-w", "--wait", "-e", "--execute",
		"-i", "--input-file", "-B", "--base", "--user", "--password", "-Q", "--quota", "-l", "--level", "-A", "-R", "-D",
		"--domains", "--exclude-domains", "-I", "-X"),
	"ssh": set("-b", "-c", "-D", "-E", "-e", "-F", "-I", "-i", "-J", "-L", "-l", "-m", "-O", "-o", "-p", "-Q", "-R",
		"-S", "-W", "-w", "-B"),
	"nc":      set("-p", "-s", "-w", "-x", "-X", "-i", "-I", "-O", "-T", "-V", "-q", "-e", "-c"),
	"scp":     set("-P", "-i", "-o", "-F", "-c", "-l", "-S", "-J"),
	"rsync":   set("-e", "--rsh", "--rsync-path", "--exclude", "--include", "--filter", "-f", "--password-file", "--port", "-T", "--temp-dir", "--log-file", "-B", "--block-size", "--bwlimit", "--timeout", "--partial-dir", "--compare-dest", "--copy-dest", "--link-dest", "--chown", "--chmod", "--files-from", "--exclude-from", "--include-from", "--out-format", "-M", "--remote-option"),
	"env":     set("-u", "--unset", "-C", "--chdir", "-S", "--split-string"),
	"sudo":    set("-u", "-g", "-h", "-p", "-C", "-D", "-r", "-t", "-U"),
	"timeout": set("-s", "--signal", "-k", "--kill-after"),
	"xargs":   set("-n", "-L", "-I", "-P", "-s", "-d", "-E", "-a", "--max-args", "--max-lines", "--max-procs", "--delimiter", "--arg-file"),
}

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, i := range items {
		m[i] = true
	}
	return m
}

// positional is the words of args that are neither options nor the value
// of one of the options that take one.
func positional(args []word, values map[string]bool) []word {
	var out []word
	for i := 0; i < len(args); i++ {
		a := args[i].text
		switch {
		case values[a]:
			i++
		case strings.HasPrefix(a, "-"):
		default:
			out = append(out, args[i])
		}
	}
	return out
}

// remoteHost is the host of an ssh or nc destination: [user@]host or a
// URL.
func remoteHost(dest string) string {
	if strings.Contains(dest, "://") {
		return hostOf(dest)
	}
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		dest = dest[i+1:]
	}
	return dest
}

// copyHost is the host of an scp, rsync or git remote argument: a URL, or
// [user@]host:path; false for a local path.
func copyHost(arg string) (string, bool) {
	if strings.Contains(arg, "://") {
		return hostOf(arg), true
	}
	before, _, found := strings.Cut(arg, ":")
	if !found || before == "" || strings.Contains(before, "/") {
		return "", false
	}
	return remoteHost(before), true
}

// PrePushInput is the pre-push hook's call: git's remote name and URL and
// the refs it pushes, as its standard input gives them.
type PrePushInput struct {
	Remote string       `json:"remote"`
	URL    string       `json:"url"`
	Refs   []PrePushRef `json:"refs"`
}

// PrePushRef is one ref a push updates.
type PrePushRef struct {
	LocalRef  string `json:"local_ref"`
	LocalSHA  string `json:"local_sha"`
	RemoteRef string `json:"remote_ref"`
	RemoteSHA string `json:"remote_sha"`
}

// prePushRisky describes each ref of a pre-push call that is not the
// session's branch pushed to origin: a ref to another remote, to another
// branch, or deleted.
func prePushRisky(raw json.RawMessage, branch string) []string {
	var in PrePushInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return []string{"push to an unreadable destination"}
	}
	var out []string
	for _, r := range riskyRefs(in, branch) {
		out = append(out, "push "+r.LocalRef+" to "+r.RemoteRef+" on "+in.Remote)
	}
	return out
}

// riskyRefs are the refs of a pre-push call that are not the session's
// branch pushed to origin.
func riskyRefs(in PrePushInput, branch string) []PrePushRef {
	var out []PrePushRef
	for _, r := range in.Refs {
		deleted := strings.Trim(r.LocalSHA, "0") == ""
		if in.Remote == "origin" && r.RemoteRef == "refs/heads/"+branch && !deleted {
			continue
		}
		out = append(out, r)
	}
	return out
}
