package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func claudeDir(configDir string) string {
	if configDir != "" {
		return configDir
	}
	return filepath.Join(home(), ".claude")
}

// liveSession is the part we use of <config>/sessions/<pid>.json. The file is internal to Claude Code,
// so everything read from it is a best-effort addition. The .key files next to it are never read.
type liveSession struct {
	Pid       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	ProcStart string `json:"procStart"`
	Bridge    string `json:"bridgeSessionId"`
	Tmux      string `json:"tmux"`
}

func readLive(configDir string, pid int) (liveSession, bool) {
	var l liveSession
	b, err := os.ReadFile(filepath.Join(claudeDir(configDir), "sessions", strconv.Itoa(pid)+".json"))
	if err != nil || json.Unmarshal(b, &l) != nil || l.SessionID == "" {
		return l, false
	}
	p, err := readProc(pid)
	if err != nil || (l.ProcStart != "" && l.ProcStart != p.Started) {
		return l, false // left behind by a crashed process
	}
	return l, true
}

func allLive(configDir string) []liveSession {
	files, _ := filepath.Glob(filepath.Join(claudeDir(configDir), "sessions", "*.json"))
	var out []liveSession
	for _, f := range files {
		pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".json"))
		if err != nil {
			continue
		}
		if l, ok := readLive(configDir, pid); ok {
			l.Pid = pid
			out = append(out, l)
		}
	}
	return out
}

// runningIDs lists the running sessions: the documented `claude agents --json`, plus the live files.
func runningIDs(claude, configDir string) map[string]int {
	out := map[string]int{}
	for _, l := range allLive(configDir) {
		out[l.SessionID] = l.Pid
	}
	env := cleanEnv()
	if configDir != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+configDir)
	}
	if b, err := output(20*time.Second, env, claude, "agents", "--json"); err == nil {
		var list []struct {
			Pid       int    `json:"pid"`
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(b, &list) == nil {
			for _, a := range list {
				if _, seen := out[a.SessionID]; a.SessionID != "" && !seen && a.Pid > 0 {
					out[a.SessionID] = a.Pid
				}
			}
		}
	}
	return out
}

// findTranscript returns the conversation file of a session, or "". A session without messages may have
// one too (it holds the Remote Control link); claude resumes it and refuses to reuse its id.
func findTranscript(configDir, sessionID string) string {
	if sessionID == "" || strings.ContainsAny(sessionID, `/\*?[`) {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(claudeDir(configDir), "projects", "*", sessionID+".jsonl"))
	for _, f := range m {
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			return f
		}
	}
	return ""
}

func eachLine(path string, from int64, fn func([]byte) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if from > 0 {
		_, _ = f.Seek(from, io.SeekStart)
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		b, err := r.ReadBytes('\n')
		if len(b) > 0 && !fn(b) {
			return
		}
		if err != nil {
			return
		}
	}
}

// history lists conversations that are not in the registry, newest first.
func history(configDir string, limit int) []*Slot {
	files, _ := filepath.Glob(filepath.Join(claudeDir(configDir), "projects", "*", "*.jsonl"))
	type item struct {
		path string
		mod  time.Time
	}
	var items []item
	for _, f := range files {
		if st, err := os.Stat(f); err == nil {
			items = append(items, item{f, st.ModTime()})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.After(items[j].mod) })
	var out []*Slot
	for _, it := range items {
		if len(out) == limit {
			break
		}
		if s := describe(it.path); s != nil {
			s.LastSeen, s.FirstSeen, s.ConfigDir = it.mod, it.mod, configDir
			out = append(out, s)
		}
	}
	return out
}

// describe reads the directory and a title from a conversation file. Unknown formats give nil.
func describe(path string) *Slot {
	s := &Slot{
		SessionID: strings.TrimSuffix(filepath.Base(path), ".jsonl"), Transcript: path,
		Source: "history", Desired: down, HadHistory: true,
	}
	first := ""
	skip := false
	n := 0
	eachLine(path, 0, func(b []byte) bool {
		n++
		var l struct {
			Type       string `json:"type"`
			Cwd        string `json:"cwd"`
			Entrypoint string `json:"entrypoint"`
			Meta       bool   `json:"isMeta"`
			Message    struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(b, &l) != nil {
			return n < 200
		}
		if strings.HasPrefix(l.Entrypoint, "sdk") {
			skip = true
			return false
		}
		if s.Cwd == "" {
			s.Cwd = l.Cwd
		}
		if l.Type == "user" && !l.Meta && first == "" {
			var txt string
			if json.Unmarshal(l.Message.Content, &txt) == nil && !strings.HasPrefix(txt, "<") {
				first = shorten(txt, 48)
			}
		}
		return n < 200 && (s.Cwd == "" || first == "")
	})
	if skip || s.Cwd == "" {
		return nil
	}
	var from int64
	if st, err := os.Stat(path); err == nil && st.Size() > 256<<10 {
		from = st.Size() - 256<<10
	}
	eachLine(path, from, func(b []byte) bool {
		if bytes.Contains(b, []byte(`"custom-title"`)) {
			var l struct {
				Title string `json:"customTitle"`
			}
			if json.Unmarshal(b, &l) == nil && l.Title != "" {
				s.Name = l.Title
			}
		}
		return true
	})
	if s.Name == "" {
		s.Name = first
	}
	return s
}

// shorten makes one printable line of at most n characters.
func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)), " ")
	if utf8.RuneCountInString(s) > n {
		s = string([]rune(s)[:n-1]) + "…"
	}
	return s
}
