package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// tmuxSocket is separate from the user's own tmux server.
func tmuxSocket() string {
	if v := os.Getenv("SESHBACK_TMUX_SOCKET"); v != "" { // for tests
		return v
	}
	return "seshback"
}

func output(limit time.Duration, env []string, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = env
	c.WaitDelay = time.Second
	return c.Output()
}

// cleanEnv drops what a surrounding claude session or tmux put into the environment.
func cleanEnv() []string {
	inside := os.Getenv("CLAUDECODE") != ""
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "TMUX" || k == "TMUX_PANE" || k == "CLAUDECODE" || k == "CLAUDE_CONFIG_DIR" {
			continue
		}
		if inside && strings.HasPrefix(k, "CLAUDE") && !strings.HasPrefix(k, "CLAUDE_CODE_USE_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func tmux(args ...string) (string, error) {
	b, err := output(10*time.Second, cleanEnv(), "tmux", append([]string{"-L", tmuxSocket()}, args...)...)
	return strings.TrimRight(string(b), "\n"), err
}

func tmuxName(s *Slot) string {
	clean := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '-'
	}, s.Name)
	if len(clean) > 24 {
		clean = clean[:24]
	}
	return strings.TrimRight(s.ID+"-"+clean, "-")
}

// tmuxOf returns the name and pane pid of the slot's session on our socket. The name may be older than a rename.
func tmuxOf(s *Slot) (string, int) {
	out, err := tmux("list-panes", "-a", "-F", "#{pane_pid} #{session_name}")
	if err != nil {
		return "", 0
	}
	for _, l := range strings.Split(out, "\n") {
		pid, name, _ := strings.Cut(l, " ")
		if name == s.ID || strings.HasPrefix(name, s.ID+"-") {
			n, _ := strconv.Atoi(pid)
			return name, n
		}
	}
	return "", 0
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// loginShell gives sessions the PATH and variables of a normal terminal.
func loginShell() string {
	sh := os.Getenv("SHELL")
	switch filepath.Base(sh) {
	case "bash", "zsh", "sh", "dash", "ksh", "fish":
		return sh
	}
	return "/bin/sh"
}

func shellCommand(configDir string, argv []string) string {
	parts := []string{"exec"}
	if configDir != "" {
		parts = append(parts, "env", quote("CLAUDE_CONFIG_DIR="+configDir))
	}
	for _, a := range argv {
		parts = append(parts, quote(a))
	}
	return strings.Join(parts, " ")
}

func tmuxStart(s *Slot, argv []string) error {
	if _, err := exec.LookPath("tmux"); err != nil {
		return errors.New("tmux is not installed")
	}
	args := []string{
		"tmux", "-L", tmuxSocket(), "new-session", "-d", "-s", tmuxName(s), "-x", "200", "-y", "50",
		"-c", s.Cwd, loginShell(), "-l", "-c", shellCommand(s.ConfigDir, argv),
	}
	// The first start creates the tmux server. In its own scope it survives the end of the
	// systemd service that called us.
	if _, err := tmux("list-sessions"); err != nil && userSystemd() {
		scoped := append([]string{"--user", "--scope", "--quiet", "--collect", "--"}, args...)
		if _, err := output(20*time.Second, cleanEnv(), "systemd-run", scoped...); err == nil {
			return nil
		}
		if name, _ := tmuxOf(s); name != "" {
			return nil
		}
	}
	_, err := output(20*time.Second, cleanEnv(), args[0], args[1:]...)
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return errors.New(strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}

func userSystemd() bool {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return false
	}
	return systemState("--user") != ""
}

// systemState returns running, degraded, stopping, ... or "" when systemd does not answer.
func systemState(args ...string) string {
	// is-system-running exits non-zero for every state except running.
	b, _ := output(5*time.Second, os.Environ(), "systemctl", append(args, "is-system-running")...)
	st := strings.TrimSpace(string(b))
	if st == "offline" || st == "unknown" {
		return ""
	}
	return st
}

func shuttingDown() bool {
	return systemState() == "stopping" || systemState("--user") == "stopping"
}
