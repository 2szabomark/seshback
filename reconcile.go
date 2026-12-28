package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// Fixed on purpose: nobody should have to tune these.
const (
	maxStartsPerRound = 3
	maxAttempts       = 5
	startTimeout      = 90 * time.Second
	stableAfter       = 10 * time.Minute
	vanishGrace       = 2 * time.Minute
	keepClosed        = 30 * 24 * time.Hour
	keepLost          = 7 * 24 * time.Hour
)

var backoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 30 * time.Minute}

// startArgs builds the claude arguments that bring a slot back.
func startArgs(s *Slot, cfg Config) []string {
	var a []string
	switch {
	case s.HadHistory:
		a = append(a, "--resume", s.SessionID)
	default: // never used: there is no conversation to resume, start it again under the same id
		a = append(a, "--session-id", s.SessionID)
		if s.Name != "" {
			a = append(a, "--name", s.Name)
		}
		if s.Remote && !contains(s.Argv, "--remote-control") {
			a = append(a, "--remote-control")
		}
	}
	a = append(a, s.Argv...)
	if s.Bypass && cfg.Bypass {
		a = append(a, "--dangerously-skip-permissions")
	}
	return a
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// refresh brings one slot in line with what actually runs. It starts nothing.
func refresh(s *Slot, now time.Time) (changed bool) {
	set := func(st string) {
		if s.State != st {
			s.State, changed = st, true
		}
	}
	if !s.alive() {
		// No hook arrived (blocked by policy, --bare): recognise our own tmux pane instead.
		if s.State == stStarting || s.State == stAttention {
			if _, pid := tmuxOf(s); pid != 0 {
				if l, ok := readLive(s.ConfigDir, pid); ok && l.SessionID == s.SessionID {
					if p, err := readProc(pid); err == nil {
						s.Pid, s.PidStarted, s.BootID, changed = pid, p.Started, bootID(), true
					}
				}
			}
		}
	}
	if s.alive() {
		set(stRunning)
		if !s.VanishedAt.IsZero() {
			s.VanishedAt, changed = time.Time{}, true
		}
		if l, ok := readLive(s.ConfigDir, s.Pid); ok {
			if l.SessionID != s.SessionID {
				s.setSession(l.SessionID, "")
				changed = true
			}
			if l.Name != "" && l.Name != s.Name {
				s.Name, changed = l.Name, true
			}
			if l.Bridge != "" && !s.Remote {
				s.Remote, changed = true, true
			}
		}
		if !s.HadHistory && findTranscript(s.ConfigDir, s.SessionID) != "" {
			s.HadHistory, changed = true, true
		}
		if s.Attempts > 0 && now.Sub(s.StartedAt) > stableAfter {
			s.Attempts, changed = 0, true
		}
		if now.Sub(s.LastSeen) > 10*time.Minute {
			s.LastSeen, changed = now, true
		}
		return changed
	}
	switch s.State {
	case stRunning:
		if s.Source == "scan" && s.BootID == bootID() && s.Desired == up {
			// Without a hook a deliberate exit looks like a crash. Do not bring it back,
			// but wait a little: the machine may be shutting down.
			if s.VanishedAt.IsZero() {
				s.VanishedAt = now
				return true
			}
			if now.Sub(s.VanishedAt) < vanishGrace {
				return changed
			}
			s.Desired = down
		}
		set(stIdle)
	case stStarting, stAttention:
		if name, _ := tmuxOf(s); name == "" {
			set(stIdle) // exited before it was ready
		} else if now.Sub(s.StartedAt) > startTimeout {
			set(stAttention)
		}
	}
	return changed
}

// prune removes old slots; pinned ones stay until the user forgets them.
func prune(r *Registry, now time.Time) (changed bool) {
	for id, s := range r.Slots {
		age := now.Sub(s.LastSeen)
		if s.Pinned || s.alive() || s.State == stStarting || s.State == stAttention {
			continue
		}
		if age > keepClosed && !(s.Remote && s.Desired == up) || s.State == stLost && age > keepLost {
			delete(r.Slots, id)
			changed = true
		}
	}
	return changed
}

type plan struct {
	slot   *Slot
	action string // start | wait | skip
	why    string
	argv   []string
}

// decide says what to do with one slot. running maps session ids to pids.
func decide(s *Slot, cfg Config, running map[string]int, now time.Time, force bool) plan {
	p := plan{slot: s, action: "skip"}
	switch {
	case s.alive():
		p.why = "running"
	case s.State == stStarting || s.State == stAttention:
		p.why = s.State
	case s.State == stRunning:
		p.why = "just ended without a hook, waiting"
	case !force && s.Desired == down:
		p.why = "closed by the user"
	case !force && !s.wanted(cfg):
		p.why = "not covered by restore: " + cfg.Restore
	case !force && s.State == stFailed:
		p.why = "failed too often, see `seshback retry`"
	case running[s.SessionID] != 0:
		p.why = fmt.Sprintf("already open in process %d", running[s.SessionID])
	default:
		p.action = "wait"
		if st, err := os.Stat(s.Cwd); err != nil || !st.IsDir() {
			p.why = "directory missing: " + s.Cwd
			s.State = stWaitCwd
			return p
		}
		if findTranscript(s.ConfigDir, s.SessionID) != "" {
			s.HadHistory = true
		} else if s.HadHistory {
			s.State = stLost
			p.action, p.why = "skip", "the conversation no longer exists"
			return p
		} else {
			// /clear and then a crash before the first message: the id has nothing to resume.
			for _, id := range s.Previous {
				if findTranscript(s.ConfigDir, id) != "" && running[id] == 0 {
					s.setSession(id, "")
					s.HadHistory = true
					break
				}
			}
		}
		if !force && now.Before(s.NextTry) {
			p.why = "next try at " + s.NextTry.Local().Format("15:04:05")
			return p
		}
		p.action, p.argv = "start", startArgs(s, cfg)
	}
	return p
}

var errLogin = errors.New("claude is not logged in; run `claude auth login`")

// loggedIn asks through the login shell, because API keys usually live in the shell profile.
func loggedIn(claude, configDir string) bool {
	_, err := output(30*time.Second, cleanEnv(), loginShell(), "-l", "-c",
		shellCommand(configDir, []string{claude, "auth", "status"}))
	var ee *exec.ExitError
	return !errors.As(err, &ee) // a timeout or missing subcommand must not block everything
}

// reconcile is one round: compare, then start what is missing.
func reconcile(w io.Writer, dry bool) error {
	unlock, err := lock("reconcile.lock", 0)
	if errors.Is(err, errLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	now := time.Now()
	reg, err := readRegistry()
	if err != nil {
		return err
	}
	pending := false
	for _, s := range reg.Slots {
		if !s.alive() || s.State != stRunning {
			pending = true
		}
	}
	if pending && shuttingDown() {
		return nil // do not fight a shutdown, and do not take it for a deliberate exit
	}
	if dry {
		for _, s := range reg.Slots {
			refresh(s, now) // in memory only
		}
	} else {
		err = update(5*time.Second, func(r *Registry) (bool, error) {
			changed := false
			for _, s := range r.Slots {
				changed = refresh(s, now) || changed
			}
			changed = prune(r, now) || changed
			reg = r
			return changed, nil
		})
		if err != nil {
			return err
		}
	}
	var todo []string
	for _, s := range reg.sorted() {
		if dry || (!s.alive() && s.wanted(cfg) && s.State != stFailed && s.State != stLost &&
			s.State != stStarting && s.State != stAttention && s.State != stRunning && !now.Before(s.NextTry)) {
			todo = append(todo, s.ID)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		return errors.New("claude is not on the PATH")
	}
	running := map[string]map[string]int{}
	login := map[string]bool{}
	started := 0
	for _, id := range todo {
		dir := reg.Slots[id].ConfigDir
		if running[dir] == nil {
			running[dir] = runningIDs(claude, dir)
			login[dir] = dry || loggedIn(claude, dir)
		}
		if dry {
			p := decide(reg.Slots[id], cfg, running[dir], now, false)
			printPlan(w, p, cfg)
			continue
		}
		if started == maxStartsPerRound {
			break
		}
		if started > 0 {
			time.Sleep(2 * time.Second)
		}
		ok, err := launch(w, id, claude, cfg, running[dir], login[dir], false)
		if err != nil {
			return err
		}
		if ok {
			started++
		}
	}
	return nil
}

func printPlan(w io.Writer, p plan, cfg Config) {
	verb := map[string]string{"start": "would start", "wait": "would wait ", "skip": "would skip "}[p.action]
	detail := p.why
	if p.action == "start" {
		detail = "claude " + joinArgs(p.argv)
		if p.slot.Bypass && !cfg.Bypass {
			detail += "   (bypass withheld by config)"
		}
	}
	fmt.Fprintf(w, "%s  %s  %-20s  %s\n", verb, p.slot.ID, shorten(p.slot.Name, 20), detail)
}

// launch starts one slot in tmux. The registry lock is held only while the state changes, so hooks never wait for tmux.
func launch(w io.Writer, id, claude string, cfg Config, running map[string]int, login, force bool) (bool, error) {
	var p plan
	var snap Slot
	now := time.Now()
	err := update(5*time.Second, func(r *Registry) (bool, error) {
		s := r.Slots[id]
		if s == nil {
			p = plan{action: "skip", why: "forgotten"}
			return false, nil
		}
		if !login {
			p = plan{slot: s, action: "wait", why: errLogin.Error()}
			changed := s.State != stLogin
			s.State = stLogin
			return changed, nil
		}
		before := s.State
		p = decide(s, cfg, running, now, force)
		if p.action == "start" {
			s.Desired, s.State, s.StartedAt = up, stStarting, now
			s.VanishedAt = time.Time{}
			s.NextTry = now.Add(backoff[min(s.Attempts, len(backoff)-1)])
			s.Attempts++
			if s.Attempts > maxAttempts && !force {
				s.State = stFailed
				p.action, p.why = "skip", fmt.Sprintf("failed %d times, see `seshback retry`", maxAttempts)
			}
		}
		snap = *s
		return p.action == "start" || s.State != before, nil
	})
	if err != nil {
		return false, err
	}
	if p.action != "start" {
		if p.slot != nil {
			fmt.Fprintf(w, "%s %s: not started: %s\n", id, p.slot.Name, p.why)
		}
		return false, nil
	}
	if err := tmuxStart(&snap, append([]string{claude}, p.argv...)); err != nil {
		fmt.Fprintf(w, "%s %s: start failed: %v\n", id, snap.Name, err)
		return false, update(5*time.Second, func(r *Registry) (bool, error) {
			if s := r.Slots[id]; s != nil && s.State == stStarting {
				s.State = stIdle
				return true, nil
			}
			return false, nil
		})
	}
	fmt.Fprintf(w, "%s %s: started in %s\n", id, snap.Name, snap.Cwd)
	return true, nil
}
