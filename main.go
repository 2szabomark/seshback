// seshback brings Claude Code sessions back the way they were started.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var version = "0.1.0"

const usage = `seshback brings Claude Code sessions back the way they were started.

  seshback enable [--restore remote|pinned|all|off] [--yes]
                                 register sessions and restore them automatically
  seshback disable               stop restoring; keep registering
  seshback uninstall [--purge]   remove everything enable created
  seshback doctor                check the environment, change nothing

  seshback ls [--all]            list sessions
  seshback resume [text]         pick earlier sessions and continue them
  seshback attach <session>      open a restored session in this terminal
  seshback keep|unkeep <session> always bring this one back / no longer
  seshback stop <session>        end a session and do not bring it back
  seshback forget <session>      remove from the list (the conversation stays)
  seshback retry <session>       try a failed session again
  seshback adopt                 register sessions that already run
  seshback restore [--dry-run]   run one restore round now

<session> is the id shown by ls, or a unique session name.
`

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		// A failing hook must never disturb the session.
		if err := runHook(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, "seshback:", err)
		}
		return
	}
	if err := dispatch(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "seshback:", err)
		os.Exit(1)
	}
}

func dispatch(args []string, w io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(w, usage)
		return nil
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	restore := fs.String("restore", "", "remote, pinned, all or off")
	yes := fs.Bool("yes", false, "do not ask")
	purge := fs.Bool("purge", false, "also remove the registry and the config")
	all := fs.Bool("all", false, "include closed sessions and earlier conversations")
	dry := fs.Bool("dry-run", false, "show what would happen")
	quiet := fs.Bool("quiet", false, "print nothing but errors")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	one := func() (string, error) {
		if fs.NArg() != 1 {
			return "", fmt.Errorf("usage: seshback %s <session>", cmd)
		}
		return fs.Arg(0), nil
	}
	change := func(done string, fn func(*Slot)) error {
		q, err := one()
		if err != nil {
			return err
		}
		var s *Slot
		err = update(5*time.Second, func(r *Registry) (bool, error) {
			if s, err = r.find(q); err != nil {
				return false, err
			}
			fn(s)
			return true, nil
		})
		if err == nil {
			fmt.Fprintf(w, "%s %s: %s\n", s.ID, s.Name, done)
		}
		return err
	}
	switch cmd {
	case "enable":
		return cmdEnable(w, *restore, *yes)
	case "disable":
		if err := removeScheduler(); err != nil {
			return err
		}
		fmt.Fprintln(w, "Automatic restore is off. Sessions are still registered; `seshback enable` turns it on again.")
		return nil
	case "uninstall":
		return cmdUninstall(w, *purge)
	case "doctor", "status":
		return cmdDoctor(w)
	case "ls", "list":
		return cmdLs(w, *all)
	case "resume":
		return cmdResume(w, strings.Join(fs.Args(), " "))
	case "attach":
		q, err := one()
		if err != nil {
			return err
		}
		r, err := readRegistry()
		if err != nil {
			return err
		}
		s, err := r.find(q)
		if err != nil {
			return err
		}
		return attach(s)
	case "keep":
		q, err := one()
		if err != nil {
			return err
		}
		if err := importHistory(q); err != nil {
			return err
		}
		return change("will always be brought back", func(s *Slot) { s.Pinned, s.Desired = true, up })
	case "unkeep":
		return change("no longer pinned", func(s *Slot) { s.Pinned = false })
	case "retry":
		return change("will be tried again in the next round", func(s *Slot) {
			s.Attempts, s.NextTry, s.Desired = 0, time.Time{}, up
			if s.State == stFailed || s.State == stLost || s.State == stLogin {
				s.State = stIdle
			}
		})
	case "forget":
		q, err := one()
		if err != nil {
			return err
		}
		return update(5*time.Second, func(r *Registry) (bool, error) {
			s, err := r.find(q)
			if err != nil {
				return false, err
			}
			delete(r.Slots, s.ID)
			fmt.Fprintf(w, "%s %s: forgotten\n", s.ID, s.Name)
			return true, nil
		})
	case "stop":
		var pid int
		err := change("stopped, will not be brought back", func(s *Slot) {
			s.Desired, s.Pinned = down, false
			if s.alive() {
				pid = s.Pid
			} else {
				_, pid = tmuxOf(s) // still starting or waiting at a question
				s.State = stIdle
			}
		})
		if err == nil && pid != 0 {
			err = syscall.Kill(pid, syscall.SIGTERM)
		}
		return err
	case "adopt":
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		n, err := adopt(cfg)
		if err == nil {
			fmt.Fprintf(w, "%d running session(s) registered\n", n)
		}
		return err
	case "restore":
		if *quiet {
			w = io.Discard
		}
		return reconcile(w, *dry)
	case "version", "--version":
		fmt.Fprintln(w, "seshback", version)
		return nil
	case "help", "--help", "-h":
		fmt.Fprint(w, usage)
		return nil
	}
	return fmt.Errorf("unknown command %q; see `seshback help`", cmd)
}

func joinArgs(a []string) string {
	out := make([]string, len(a))
	for i, s := range a {
		if s == "" || strings.ContainsAny(s, " \t\n'\"$`\\;&|<>()*?[]{}#~!") {
			s = quote(s)
		}
		out[i] = s
	}
	return strings.Join(out, " ")
}

func ago(t time.Time) string {
	switch d := time.Since(t); {
	case d < 11*time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func tildePath(p string) string {
	if h := home(); h != "" && (p == h || strings.HasPrefix(p, h+"/")) {
		return "~" + p[len(h):]
	}
	return p
}

func stateText(s *Slot) string {
	switch {
	case s.alive():
		return "running"
	case s.Source == "history":
		return "earlier"
	case s.Desired == down:
		return "closed"
	case s.State == stIdle || s.State == stRunning:
		return "ended"
	}
	return s.State
}

// collect returns the registry plus conversations it does not know, newest first.
func collect(withHistory bool) (*Registry, []*Slot, error) {
	r, err := readRegistry()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	for _, s := range r.Slots {
		refresh(s, now) // in memory only
	}
	list := r.sorted()
	if withHistory {
		known := map[string]bool{}
		for _, s := range list {
			known[s.SessionID] = true
			for _, p := range s.Previous {
				known[p] = true
			}
		}
		for _, h := range history(os.Getenv("CLAUDE_CONFIG_DIR"), 100) {
			if !known[h.SessionID] {
				list = append(list, h)
			}
		}
	}
	return r, list, nil
}

func cmdLs(w io.Writer, all bool) error {
	_, list, err := collect(all)
	if err != nil {
		return err
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "ID\tNAME\tSTATE\tREMOTE\tKEEP\tSEEN\tDIRECTORY")
	n := 0
	for _, s := range list {
		if !all && s.Desired == down {
			continue
		}
		n++
		id := s.ID
		if id == "" {
			id = s.SessionID
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, shorten(s.Name, 32), stateText(s),
			mark(s.Remote), mark(s.Pinned), ago(s.LastSeen), tildePath(s.Cwd))
	}
	if err := t.Flush(); err != nil {
		return err
	}
	for _, s := range list {
		if s.State == stAttention {
			fmt.Fprintf(w, "\n%s waits for an answer; open it with: seshback attach %s\n", s.ID, s.ID)
		}
		if len(s.Dropped) > 0 && s.Desired == up {
			fmt.Fprintf(w, "\n%s was started with %s, which is not stored; it comes back without.\n", s.ID, strings.Join(s.Dropped, ", "))
		}
	}
	if n == 0 && !all {
		fmt.Fprintln(w, "\nNothing is registered as open. `seshback ls --all` also shows earlier conversations.")
	}
	return nil
}

func mark(b bool) string {
	if b {
		return "yes"
	}
	return "-"
}

func attach(s *Slot) error {
	name, _ := tmuxOf(s)
	if name == "" {
		if s.alive() {
			return fmt.Errorf("%s runs in a terminal seshback did not open (process %d)", s.ID, s.Pid)
		}
		return fmt.Errorf("%s is not running; use `seshback resume %s`", s.ID, s.Name)
	}
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	return syscall.Exec(bin, []string{"tmux", "-L", tmuxSocket(), "attach-session", "-t", "=" + name}, cleanEnv())
}

// importHistory registers an earlier conversation given by its full id.
func importHistory(q string) error {
	return update(5*time.Second, func(r *Registry) (bool, error) {
		if _, err := r.find(q); err == nil {
			return false, nil
		}
		dir := os.Getenv("CLAUDE_CONFIG_DIR")
		f := findTranscript(dir, q)
		if f == "" {
			return false, nil
		}
		if s := describe(f); s != nil {
			s.ConfigDir, s.FirstSeen, s.LastSeen = dir, time.Now(), time.Now()
			r.add(s)
			return true, nil
		}
		return false, nil
	})
}

// pick parses "2", "1,3-5" or "all" against n entries.
func pick(in string, n int) ([]int, error) {
	in = strings.TrimSpace(in)
	if in == "all" {
		in = fmt.Sprintf("1-%d", n)
	}
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.FieldsFunc(in, func(r rune) bool { return r == ',' || r == ' ' }) {
		a, b, isRange := strings.Cut(part, "-")
		if !isRange {
			b = a
		}
		from, err1 := strconv.Atoi(a)
		to, err2 := strconv.Atoi(b)
		if err1 != nil || err2 != nil || from < 1 || to > n || from > to {
			return nil, fmt.Errorf("%q is not a number or range between 1 and %d", part, n)
		}
		for i := from; i <= to; i++ {
			if !seen[i] {
				seen[i] = true
				out = append(out, i-1)
			}
		}
	}
	return out, nil
}

func cmdResume(w io.Writer, filter string) error {
	claude, err := exec.LookPath("claude")
	if err != nil {
		return errors.New("claude is not on the PATH")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	_, all, err := collect(true)
	if err != nil {
		return err
	}
	var list []*Slot
	f := strings.ToLower(filter)
	for _, s := range all {
		if s.ID == filter && filter != "" || s.SessionID == filter {
			list = []*Slot{s}
			break
		}
		if f == "" || strings.Contains(strings.ToLower(s.Name+" "+s.Cwd), f) {
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return errors.New("no matching session")
	}
	if len(list) > 40 {
		list = list[:40]
	}
	chosen := []int{0}
	if len(list) > 1 {
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for i, s := range list {
			fmt.Fprintf(t, "%3d\t%s\t%s\t%s\t%s\n", i+1, shorten(s.Name, 40), stateText(s), ago(s.LastSeen), tildePath(s.Cwd))
		}
		t.Flush()
		fmt.Fprint(w, "Continue which (2 or 1,3-5 or all; empty = none)? ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if chosen, err = pick(line, len(list)); err != nil {
			return err
		}
	}
	if len(chosen) == 0 {
		return nil
	}
	if len(chosen) == 1 {
		return resumeHere(w, list[chosen[0]], claude, cfg)
	}
	var ids []string
	err = update(5*time.Second, func(r *Registry) (bool, error) {
		for _, i := range chosen {
			s := list[i]
			if s.ID == "" {
				r.add(s)
			}
			ids = append(ids, s.ID)
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	cfg.Bypass = true // the user is here and asks for it
	running := map[string]map[string]int{}
	for n, i := range chosen {
		dir := list[i].ConfigDir
		if running[dir] == nil {
			running[dir] = runningIDs(claude, dir)
		}
		if _, err := launch(w, ids[n], claude, cfg, running[dir], true, true); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, "Open one with: seshback attach <id>")
	return nil
}

// resumeHere replaces this process with claude, unless the session is already open.
func resumeHere(w io.Writer, s *Slot, claude string, cfg Config) error {
	if name, _ := tmuxOf(s); s.ID != "" && name != "" {
		return attach(s)
	}
	cfg.Bypass = true
	p := decide(s, cfg, runningIDs(claude, s.ConfigDir), time.Now(), true)
	if p.action != "start" {
		return fmt.Errorf("%s: %s", s.Name, p.why)
	}
	fmt.Fprintf(w, "cd %s && claude %s\n", joinArgs([]string{s.Cwd}), joinArgs(p.argv))
	if err := os.Chdir(s.Cwd); err != nil {
		return err
	}
	env := os.Environ()
	if s.ConfigDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+s.ConfigDir)
	}
	return syscall.Exec(claude, append([]string{"claude"}, p.argv...), env)
}

func cmdDoctor(w io.Writer) error {
	bad := 0
	line := func(ok bool, what, hint string) {
		if ok {
			fmt.Fprintf(w, "ok    %s\n", what)
			return
		}
		bad++
		fmt.Fprintf(w, "FAIL  %s: %s\n", what, hint)
	}
	claude, err := exec.LookPath("claude")
	line(err == nil, "claude on the PATH", "install Claude Code")
	if err == nil {
		v, _ := output(20*time.Second, os.Environ(), claude, "--version")
		fmt.Fprintf(w, "      %s\n", strings.TrimSpace(string(v)))
		line(loggedIn(claude, os.Getenv("CLAUDE_CONFIG_DIR")), "logged in", "run `claude auth login`")
		_, err := output(20*time.Second, os.Environ(), claude, "agents", "--json")
		line(err == nil, "claude agents --json", "update Claude Code; running sessions cannot be listed")
		line(pluginInstalled(), "plugin installed", "run `seshback enable`")
	}
	_, err = exec.LookPath("tmux")
	line(err == nil, "tmux", "install tmux; restoring needs it")
	line(platformSupported, "supported system", "automatic restore works only on Linux for now")
	sch := scheduler()
	line(sch != "none", "schedule: "+sch, "run `seshback enable`")
	if sch == "systemd timer" {
		line(linger() != "no", "sessions survive logout", "sudo loginctl enable-linger "+userName())
	}
	cfg, err := loadConfig()
	line(err == nil, "config", fmt.Sprint(err))
	fmt.Fprintf(w, "      restore: %s, bypass: %v\n", cfg.Restore, cfg.Bypass)
	r, err := readRegistry()
	line(err == nil, "registry", fmt.Sprint(err))
	if err == nil {
		n := map[string]int{}
		for _, s := range r.Slots {
			n[stateText(s)]++
		}
		fmt.Fprintf(w, "      %d session(s) %v\n", len(r.Slots), n)
	}
	for _, f := range foreignAutostart() {
		fmt.Fprintf(w, "note  %s also starts claude; the same session could be opened twice\n", f)
	}
	if bad > 0 {
		return fmt.Errorf("%d problem(s) found", bad)
	}
	return nil
}
