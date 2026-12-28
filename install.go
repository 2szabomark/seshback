package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"
)

const (
	pluginRef  = "seshback@seshback"
	cronMarker = "# seshback"
)

func selfPath() (string, error) {
	// The PATH entry survives upgrades (Homebrew links into a versioned directory).
	if p, err := exec.LookPath("seshback"); err == nil {
		if a, err := filepath.Abs(p); err == nil && sameFile(a) {
			return a, nil
		}
	}
	return os.Executable()
}

func sameFile(p string) bool {
	me, err := os.Executable()
	if err != nil {
		return false
	}
	a, err1 := os.Stat(p)
	b, err2 := os.Stat(me)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

func run(limit time.Duration, name string, args ...string) error {
	_, err := output(limit, os.Environ(), name, args...)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return fmt.Errorf("%s %s: %s", name, joinArgs(args), shorten(string(ee.Stderr), 300))
	}
	return err
}

func pluginDir() string { return filepath.Join(dataDir(), "marketplace") }

func writePlugin(self string) error {
	hook := map[string]any{"type": "command", "timeout": 5,
		"command": fmt.Sprintf("[ -x %s ] && exec %s hook; exit 0", quote(self), quote(self))}
	entry := []any{map[string]any{"hooks": []any{hook}}}
	root := filepath.Join(pluginDir(), "plugins", "seshback")
	files := map[string]any{
		filepath.Join(pluginDir(), ".claude-plugin", "marketplace.json"): map[string]any{
			"name": "seshback", "owner": map[string]any{"name": "seshback"},
			"description": "Local marketplace created by seshback enable",
			"plugins": []any{map[string]any{"name": "seshback", "source": "./plugins/seshback",
				"description": "Registers sessions so that seshback can bring them back"}},
		},
		filepath.Join(root, ".claude-plugin", "plugin.json"): map[string]any{
			"name": "seshback", "version": version, "author": map[string]any{"name": "seshback"},
			"description": "Registers sessions so that seshback can bring them back",
		},
		filepath.Join(root, "hooks", "hooks.json"): map[string]any{
			"hooks": map[string]any{"SessionStart": entry, "SessionEnd": entry},
		},
	}
	for p, v := range files {
		if err := writeJSON(p, v); err != nil {
			return err
		}
	}
	return nil
}

func pluginInstalled() bool {
	b, err := output(30*time.Second, os.Environ(), "claude", "plugin", "list", "--json")
	if err != nil {
		return false
	}
	var l []struct {
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
	}
	if json.Unmarshal(b, &l) != nil {
		return strings.Contains(string(b), pluginRef)
	}
	for _, p := range l {
		if p.ID == pluginRef {
			return p.Enabled == nil || *p.Enabled
		}
	}
	return false
}

func installPlugin(self string) error {
	if err := writePlugin(self); err != nil {
		return err
	}
	_ = run(time.Minute, "claude", "plugin", "uninstall", pluginRef) // refresh an older copy
	_ = run(time.Minute, "claude", "plugin", "marketplace", "remove", "seshback")
	if err := run(time.Minute, "claude", "plugin", "marketplace", "add", pluginDir()); err != nil {
		return err
	}
	return run(time.Minute, "claude", "plugin", "install", pluginRef)
}

func unitDir() string {
	if v := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(v) {
		return filepath.Join(v, "systemd", "user")
	}
	return filepath.Join(home(), ".config", "systemd", "user")
}

func unitQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
}

// stablePath is the PATH for the scheduler, without directories that belong to the current session only.
func stablePath() string {
	var out []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if st, err := os.Stat(d); err != nil || !st.IsDir() || !filepath.IsAbs(d) || contains(out, d) ||
			strings.HasPrefix(d, claudeDir(os.Getenv("CLAUDE_CONFIG_DIR"))+"/") {
			continue
		}
		out = append(out, d)
	}
	return strings.Join(out, ":")
}

func units(self string) (service, timer string) {
	exe := strings.ReplaceAll(unitQuote(self), "$", "$$")
	service = "[Unit]\nDescription=Bring back Claude Code sessions (seshback)\n\n[Service]\nType=oneshot\n" +
		"ExecStart=" + exe + " restore --quiet\n" +
		"Environment=" + unitQuote("PATH="+stablePath()) + "\n" +
		"KillMode=process\nTimeoutStartSec=180\n"
	timer = "[Unit]\nDescription=Run seshback every minute\n\n[Timer]\nOnStartupSec=15s\nOnUnitInactiveSec=60s\n" +
		"AccuracySec=5s\n\n[Install]\nWantedBy=timers.target\n"
	return service, timer
}

// installScheduler returns what it set up.
func installScheduler(self string) (string, error) {
	if userSystemd() {
		service, timer := units(self)
		if err := os.MkdirAll(unitDir(), 0o755); err != nil {
			return "", err
		}
		for name, text := range map[string]string{"seshback.service": service, "seshback.timer": timer} {
			if err := os.WriteFile(filepath.Join(unitDir(), name), []byte(text), 0o644); err != nil {
				return "", err
			}
		}
		if err := run(20*time.Second, "systemctl", "--user", "daemon-reload"); err != nil {
			return "", err
		}
		return "systemd timer", run(20*time.Second, "systemctl", "--user", "enable", "--now", "seshback.timer")
	}
	if _, err := exec.LookPath("crontab"); err == nil {
		if strings.ContainsAny(self+stablePath(), "%\n") {
			return "", errors.New("the PATH contains a character crontab cannot hold")
		}
		job := fmt.Sprintf("PATH=%s SHELL=%s %s restore --quiet %s",
			quote(stablePath()), quote(loginShell()), quote(self), cronMarker)
		return "crontab", editCron([]string{"@reboot " + job, "* * * * * " + job})
	}
	return "", errors.New("neither a systemd user instance nor crontab is available; `seshback restore` still works by hand")
}

// editCron replaces our crontab lines and keeps all others.
func editCron(ours []string) error {
	b, err := output(10*time.Second, os.Environ(), "crontab", "-l")
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && strings.Contains(string(ee.Stderr), "no crontab")) {
		return fmt.Errorf("reading the crontab: %w", err) // never overwrite what we could not read
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if l != "" && !strings.HasSuffix(l, cronMarker) {
			lines = append(lines, l)
		}
	}
	lines = append(lines, ours...)
	c := exec.Command("crontab", "-")
	c.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	return c.Run()
}

func scheduler() string {
	if userSystemd() {
		b, _ := output(5*time.Second, os.Environ(), "systemctl", "--user", "is-active", "seshback.timer")
		if strings.TrimSpace(string(b)) == "active" {
			return "systemd timer"
		}
	}
	if b, err := output(5*time.Second, os.Environ(), "crontab", "-l"); err == nil && strings.Contains(string(b), cronMarker) {
		return "crontab"
	}
	return "none"
}

func removeScheduler() error {
	var errs []error
	for _, n := range []string{"seshback.timer", "seshback.service"} {
		p := filepath.Join(unitDir(), n)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if n == "seshback.timer" {
			errs = append(errs, run(20*time.Second, "systemctl", "--user", "disable", "--now", n))
		}
		errs = append(errs, os.Remove(p))
	}
	if userSystemd() {
		_ = run(20*time.Second, "systemctl", "--user", "daemon-reload")
	}
	if b, err := output(5*time.Second, os.Environ(), "crontab", "-l"); err == nil && strings.Contains(string(b), cronMarker) {
		errs = append(errs, editCron(nil))
	}
	return errors.Join(errs...)
}

func userName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

// linger is yes, no, or "" when it does not apply.
func linger() string {
	b, err := output(5*time.Second, os.Environ(), "loginctl", "show-user", userName(), "-p", "Linger", "--value")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func ask(in *bufio.Reader, w io.Writer, q string) bool {
	fmt.Fprintf(w, "%s [Y/n] ", q)
	l, err := in.ReadString('\n')
	if err != nil && l == "" {
		fmt.Fprintln(w)
		return false // no terminal: --yes is the way to agree in scripts
	}
	l = strings.ToLower(strings.TrimSpace(l))
	return l == "" || l == "y" || l == "yes"
}

func cmdEnable(w io.Writer, restore string, yes bool) error {
	if !platformSupported {
		return errors.New("automatic restore works only on Linux for now")
	}
	for _, need := range []string{"claude", "tmux"} {
		if _, err := exec.LookPath(need); err != nil {
			return fmt.Errorf("%s is not on the PATH; install it first, then run `seshback enable` again", need)
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if restore != "" {
		if !validRestore(restore) {
			return fmt.Errorf("--restore must be remote, pinned, all or off")
		}
		cfg.Restore = restore
	}
	self, err := selfPath()
	if err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	fmt.Fprintf(w, "This will:\n"+
		"  - install a Claude Code plugin with two hooks that register your sessions\n"+
		"  - run `seshback restore` at boot and every minute\n"+
		"  - bring back: %s\n", cfg.Restore)
	if cfg.Bypass {
		fmt.Fprintln(w, "  - give back --dangerously-skip-permissions to sessions that had it, with nobody watching\n"+
			"    (set \"bypass\": false in config.json to prevent that)")
	}
	if !yes && !ask(in, w, "Continue?") {
		return errors.New("nothing was changed")
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	if err := installPlugin(self); err != nil {
		return fmt.Errorf("installing the plugin: %w", err)
	}
	fmt.Fprintln(w, "ok   plugin installed")
	n, err := adopt(cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "ok   %d running session(s) registered\n", n)
	kind, err := installScheduler(self)
	if err != nil {
		return fmt.Errorf("setting up the schedule: %w", err)
	}
	fmt.Fprintf(w, "ok   %s active\n", kind)
	if kind == "systemd timer" && linger() == "no" {
		fmt.Fprintln(w, "Sessions stop when you log out and return only at your next login, unless lingering is on.")
		if yes || ask(in, w, "Turn on lingering for your user?") {
			if err := run(20*time.Second, "loginctl", "--no-ask-password", "enable-linger", userName()); err != nil {
				fmt.Fprintf(w, "note could not turn it on; run: sudo loginctl enable-linger %s\n", userName())
			} else {
				_ = update(5*time.Second, func(r *Registry) (bool, error) { r.LingerSetBy = true; return true, nil })
				fmt.Fprintln(w, "ok   lingering on")
			}
		}
	}
	for _, f := range foreignAutostart() {
		fmt.Fprintf(w, "note %s also starts claude; the same session could be opened twice. Disable one of the two.\n", f)
	}
	return nil
}

// foreignAutostart finds the user's own units that start claude.
func foreignAutostart() []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(unitDir(), "*.service"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil || filepath.Base(f) == "seshback.service" {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "ExecStart") && strings.Contains(l, "claude") {
				out = append(out, filepath.Base(f))
				break
			}
		}
	}
	return out
}

// adopt registers interactive sessions that already run.
func adopt(cfg Config) (int, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	live := allLive(dir)
	n := 0
	now := time.Now()
	err := update(5*time.Second, func(r *Registry) (bool, error) {
		for _, l := range live {
			p, nested, err := owningClaude(l.Pid)
			if err != nil || nested || p.Pid != l.Pid || (l.Kind != "" && l.Kind != "interactive") || r.byProcess(p) != nil {
				continue
			}
			cwd := l.Cwd
			if cwd == "" {
				cwd = procCwd(l.Pid)
			}
			args, _ := claudeArgs(p.Argv)
			f := filterArgv(args, cwd)
			if f.Print || cfg.excluded(cwd) {
				continue
			}
			s := r.bySession(l.SessionID, dir)
			if s == nil {
				s = r.add(&Slot{Cwd: cwd, ConfigDir: dir, FirstSeen: now})
			}
			s.setSession(l.SessionID, "")
			s.Name, s.Argv, s.Dropped, s.Bypass = l.Name, f.Args, f.Dropped, f.Bypass
			s.Remote = s.Remote || f.Remote || l.Bridge != ""
			s.Pid, s.PidStarted, s.BootID = p.Pid, p.Started, bootID()
			s.Source, s.Desired, s.State, s.StartedAt, s.LastSeen = "scan", up, stRunning, now, now
			n++
		}
		return n > 0, nil
	})
	return n, err
}

func cmdUninstall(w io.Writer, purge bool) error {
	var errs []error
	step := func(what string, err error) {
		if err != nil {
			errs = append(errs, err)
			fmt.Fprintf(w, "FAIL %s: %v\n", what, err)
			return
		}
		fmt.Fprintf(w, "ok   %s\n", what)
	}
	step("schedule removed", removeScheduler())
	if _, err := os.Stat(pluginDir()); err == nil {
		err := run(time.Minute, "claude", "plugin", "uninstall", pluginRef)
		step("plugin removed", errors.Join(err, run(time.Minute, "claude", "plugin", "marketplace", "remove", "seshback")))
		if len(errs) == 0 {
			cached := filepath.Join(claudeDir(os.Getenv("CLAUDE_CONFIG_DIR")), "plugins", "cache", "seshback")
			step("plugin files removed", errors.Join(os.RemoveAll(cached), os.RemoveAll(dataDir())))
		}
	}
	if r, err := readRegistry(); err == nil && r.LingerSetBy {
		if err := run(20*time.Second, "loginctl", "--no-ask-password", "disable-linger", userName()); err != nil {
			step("lingering off", err)
		} else {
			step("lingering off", update(5*time.Second, func(r *Registry) (bool, error) { r.LingerSetBy = false; return true, nil }))
		}
	}
	if purge {
		step("registry removed", os.RemoveAll(stateDir()))
		step("config removed", os.RemoveAll(configDir()))
	} else {
		fmt.Fprintf(w, "kept %s and %s (use --purge to remove them)\n", stateDir(), configDir())
	}
	fmt.Fprintln(w, "Running sessions and all conversations were left alone.")
	return errors.Join(errs...)
}
