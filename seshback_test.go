package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFilterArgv(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "s.json"), []byte("{}"), 0o600)
	cases := []struct {
		name, in, args, dropped string
		bypass, remote, print   bool
	}{
		{name: "plain"},
		{name: "prompt is dropped", in: "fix|--model|opus", args: "--model|opus"},
		{name: "prompt after --", in: "--verbose|--|--model|secret", args: "--verbose"},
		{name: "resume replaced", in: "--resume|abc|--continue|-n|x|--session-id|y"},
		{name: "remote title not replayed", in: "--remote-control|my box|--model|opus", args: "--remote-control|--model|opus", remote: true},
		{name: "bypass", in: "--dangerously-skip-permissions", bypass: true},
		{name: "bypass mode", in: "--permission-mode|bypassPermissions", bypass: true},
		{name: "bypass mode inline", in: "--permission-mode=bypassPermissions", bypass: true},
		{name: "other mode", in: "--permission-mode|plan", args: "--permission-mode|plan"},
		{name: "settings file", in: "--settings|s.json", args: "--settings|s.json"},
		{name: "inline settings", in: `--settings|{"env":{"TOKEN":"hunter2"}}`, dropped: "--settings"},
		{name: "inline settings =", in: `--settings={"TOKEN":"hunter2"}`, dropped: "--settings"},
		{name: "one inline mcp spoils all", in: `--mcp-config|s.json|{"t":"hunter2"}`, dropped: "--mcp-config"},
		{name: "unknown flag", in: "--api-token|hunter2|--verbose", args: "--verbose", dropped: "--api-token"},
		{name: "unknown inline", in: "--api-token=hunter2", dropped: "--api-token"},
		{name: "system prompt text", in: "--system-prompt|hunter2", dropped: "--system-prompt"},
		{name: "variadic", in: "--add-dir|a|b|--ide", args: "--add-dir|a|b|--ide"},
		{name: "print", in: "-p|hi", print: true},
	}
	for _, c := range cases {
		var in []string
		if c.in != "" {
			in = strings.Split(c.in, "|")
		}
		f := filterArgv(in, dir)
		if strings.Join(f.Args, "|") != c.args || strings.Join(f.Dropped, "|") != c.dropped ||
			f.Bypass != c.bypass || f.Remote != c.remote || f.Print != c.print {
			t.Errorf("%s: got %+v", c.name, f)
		}
		if strings.Contains(fmt.Sprint(f), "hunter2") {
			t.Errorf("%s: a secret would be stored: %+v", c.name, f)
		}
	}
}

func TestClaudeArgs(t *testing.T) {
	for in, want := range map[string]bool{
		"claude|x": true, "/usr/bin/claude": true, "node|/x/@anthropic-ai/claude-code/cli.js|-c": true,
		"bash|-c|claude": false, "tmux|new|claude": false, "node|server.js": false, "vim|claude": false,
	} {
		if _, ok := claudeArgs(strings.Split(in, "|")); ok != want {
			t.Errorf("%s: %v", in, ok)
		}
	}
}

func me(t *testing.T) Proc {
	p, err := readProc(os.Getpid())
	if err != nil {
		t.Skip(err)
	}
	p.Argv = []string{"claude", "--model", "haiku", "--remote-control"}
	return p
}

func TestHookLifecycle(t *testing.T) {
	r := &Registry{Slots: map[string]*Slot{}}
	p, cfg, now := me(t), Config{Restore: "remote", ExcludeCwd: []string{"/skip/*"}}, time.Now()
	hook := func(event, id, why string) bool {
		return applyHook(r, cfg, hookInput{SessionID: id, Cwd: "/w", Event: event, Source: why, Reason: why, Title: "t"}, p, "", now)
	}
	if applyHook(r, cfg, hookInput{SessionID: "z", Cwd: "/skip/a/b", Event: "SessionStart"}, p, "", now) {
		t.Fatal("excluded directory was registered")
	}
	hook("SessionStart", "a", "startup")
	hook("SessionEnd", "a", "clear")
	hook("SessionStart", "b", "clear")
	if len(r.Slots) != 1 {
		t.Fatalf("/clear must keep the slot, got %d", len(r.Slots))
	}
	s := r.sorted()[0]
	if s.SessionID != "b" || !reflect.DeepEqual(s.Previous, []string{"a"}) || s.Desired != up || !s.wanted(cfg) {
		t.Fatalf("after /clear: %+v", s)
	}
	for reason, want := range map[string]string{"other": up, "something_new": up, "prompt_input_exit": down, "logout": down} {
		s.Desired = up
		hook("SessionEnd", "b", reason)
		if s.Desired != want {
			t.Errorf("%s: desired %s", reason, s.Desired)
		}
	}
	// Resumed by another process without the flag: same slot, still remote.
	old := p
	p.Started, p.Argv = "other", []string{"claude", "--resume", "b"}
	hook("SessionStart", "b", "resume")
	if len(r.Slots) != 1 || !s.Remote || s.Desired != up || s.PidStarted != "other" {
		t.Fatalf("after resume: %+v", s)
	}
	// The older process of a double open must not close the slot.
	p = old
	if hook("SessionEnd", "b", "prompt_input_exit") || s.Desired != up {
		t.Fatal("the end of an older process closed the slot")
	}
}

func TestConcurrentUpdates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := update(20*time.Second, func(r *Registry) (bool, error) {
				r.add(&Slot{SessionID: fmt.Sprint(i)})
				return true, nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	r, err := readRegistry()
	if err != nil || len(r.Slots) != 50 {
		t.Fatalf("%v, %d slots", err, len(r.Slots))
	}
	st, _ := os.Stat(registryPath())
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
}

func TestScannedSlot(t *testing.T) {
	now := time.Now()
	gone := func() *Slot {
		return &Slot{ID: "x", Source: "scan", State: stRunning, Desired: up, Pid: 1 << 30, PidStarted: "1", BootID: bootID()}
	}
	s := gone()
	refresh(s, now)
	if s.Desired != up {
		t.Error("closed without the grace period")
	}
	refresh(s, now.Add(3*time.Minute))
	if s.Desired != down {
		t.Error("a scanned session that ended must stay closed")
	}
	s = gone()
	s.BootID = "previous boot"
	refresh(s, now)
	if s.Desired != up || s.State != stIdle {
		t.Errorf("after a reboot: %+v", s)
	}
}

func TestPick(t *testing.T) {
	for in, want := range map[string]string{"2": "[1]", "1,3-4": "[0 2 3]", "all": "[0 1 2 3 4]", "": "[]", "1 1": "[0]"} {
		got, err := pick(in, 5)
		if err != nil || fmt.Sprint(append([]int{}, got...)) != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"0", "6", "3-1", "x"} {
		if _, err := pick(in, 5); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// TestRestore drives real reconcile rounds in tmux against a fake claude.
func TestRestore(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil || !platformSupported {
		t.Skip("needs Linux and tmux")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	work := filepath.Join(dir, "it's work")
	conf := filepath.Join(dir, "claude config")
	for _, d := range []string{bin, work, filepath.Join(conf, "sessions"), filepath.Join(conf, "projects", "p")} {
		os.MkdirAll(d, 0o755)
	}
	calls := filepath.Join(dir, "calls")
	// The name must be "claude", so the script is run as: claude -> sh script named claude.
	fake := `#!/bin/sh
case "$1" in
agents) echo '[]'; exit 0;;
auth) [ ! -e "` + dir + `/loggedout" ]; exit $?;;
esac
echo "$PWD|$CLAUDE_CONFIG_DIR|$*" >> "` + calls + `"
[ -e "` + dir + `/crash" ] && exit 1
[ -e "` + dir + `/silent" ] || echo "{\"pid\":$$,\"sessionId\":\"$2\",\"bridgeSessionId\":\"b\"}" > "$CLAUDE_CONFIG_DIR/sessions/$$.json"
while :; do sleep 0.2; done
`
	os.WriteFile(filepath.Join(bin, "claude"), []byte(fake), 0o755)
	os.WriteFile(filepath.Join(conf, "projects", "p", "sid-1.jsonl"), []byte(`{"type":"user","cwd":"/x"}`+"\n"), 0o600)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	sock := fmt.Sprintf("seshback-test-%d", os.Getpid())
	t.Setenv("SESHBACK_TMUX_SOCKET", sock)
	t.Cleanup(func() { exec.Command("tmux", "-L", sock, "kill-server").Run() })

	edit := func(fn func(*Slot)) *Slot {
		t.Helper()
		var out Slot
		err := update(time.Second, func(r *Registry) (bool, error) {
			s := r.bySession("sid-1", conf)
			if s == nil {
				s = r.add(&Slot{SessionID: "sid-1", ConfigDir: conf, Cwd: work, Name: "my box", Source: "hook",
					Desired: up, Remote: true, Bypass: true, Argv: []string{"--model", "a b"}, LastSeen: time.Now()})
			}
			fn(s)
			out = *s
			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return &out
	}
	round := func() string {
		t.Helper()
		var b bytes.Buffer
		if err := reconcile(&b, false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(700 * time.Millisecond)
		return b.String()
	}
	count := func() int { b, _ := os.ReadFile(calls); return strings.Count(string(b), "\n") }
	look := func(*Slot) {}

	edit(look)
	os.WriteFile(filepath.Join(dir, "loggedout"), nil, 0o600)
	round()
	if s := edit(look); s.State != stLogin || count() != 0 {
		t.Fatalf("logged out: %s, %d starts", s.State, count())
	}
	os.Remove(filepath.Join(dir, "loggedout"))

	edit(func(s *Slot) { s.Cwd = work + "/missing" })
	round()
	if s := edit(look); s.State != stWaitCwd || s.Attempts != 0 {
		t.Fatalf("missing directory: %+v", s)
	}
	edit(func(s *Slot) { s.Cwd = work })

	round()
	b, _ := os.ReadFile(calls)
	want := work + "|" + conf + "|--resume sid-1 --model a b --dangerously-skip-permissions\n"
	if string(b) != want {
		t.Fatalf("started as\n%swant\n%s", b, want)
	}
	round()
	round()
	if s := edit(look); s.State != stRunning || !s.alive() || count() != 1 {
		t.Fatalf("running session was started again: %s, %d starts", s.State, count())
	}

	// Crash: comes back after the backoff, not before.
	kill := func() {
		s := edit(look)
		p, _ := os.FindProcess(s.Pid)
		p.Kill()
		time.Sleep(300 * time.Millisecond)
	}
	kill()
	round()
	if count() != 1 {
		t.Fatal("backoff ignored")
	}
	edit(func(s *Slot) { s.NextTry = time.Time{} })
	round()
	round()
	if s := edit(look); count() != 2 || s.State != stRunning {
		t.Fatalf("not restored after a crash: %s, %d starts", s.State, count())
	}

	// Closed on purpose: stays closed.
	edit(func(s *Slot) { s.Desired = down })
	kill()
	edit(func(s *Slot) { s.NextTry = time.Time{} })
	round()
	if count() != 2 {
		t.Fatal("a closed session came back")
	}

	// Open elsewhere: never opened twice.
	other := exec.Command("sleep", "60")
	other.Start()
	defer other.Process.Kill()
	live := filepath.Join(conf, "sessions", fmt.Sprint(other.Process.Pid)+".json")
	os.WriteFile(live, []byte(`{"sessionId":"sid-1"}`), 0o600)
	edit(func(s *Slot) { s.Desired, s.State, s.Attempts = up, stIdle, 0 })
	if out := round(); count() != 2 || !strings.Contains(out, "already open") {
		t.Fatalf("double open: %q", out)
	}
	os.Remove(live)

	// Waiting at a question: reported, neither killed nor started again.
	os.WriteFile(filepath.Join(dir, "silent"), nil, 0o600)
	round()
	edit(func(s *Slot) { s.StartedAt = time.Now().Add(-2 * startTimeout); s.NextTry = time.Time{} })
	round()
	round()
	s := edit(look)
	if name, _ := tmuxOf(s); s.State != stAttention || count() != 3 || name == "" {
		t.Fatalf("question: %s, %d starts", s.State, count())
	}
	exec.Command("tmux", "-L", sock, "kill-server").Run()
	os.Remove(filepath.Join(dir, "silent"))

	// Crash loop: gives up.
	os.WriteFile(filepath.Join(dir, "crash"), nil, 0o600)
	edit(func(s *Slot) { s.Attempts, s.State = 0, stIdle })
	for i := 0; i < maxAttempts+3; i++ {
		edit(func(s *Slot) { s.NextTry = time.Time{} })
		round()
	}
	if s := edit(look); s.State != stFailed || count() != 3+maxAttempts {
		t.Fatalf("crash loop: %s, %d starts", s.State, count())
	}
}

func TestStartArgs(t *testing.T) {
	s := &Slot{SessionID: "i", Name: "n", Remote: true, Bypass: true, Argv: []string{"--ide"}}
	if got := joinArgs(startArgs(s, Config{})); got != "--session-id i --name n --remote-control --ide" {
		t.Error("never used:", got)
	}
	s.HadHistory = true
	if got := joinArgs(startArgs(s, Config{Bypass: true})); got != "--resume i --ide --dangerously-skip-permissions" {
		t.Error("used:", got)
	}
}
