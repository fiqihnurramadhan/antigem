package claude

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The fake CLI writes which config folders it was started with, then a transcript for its first prompt.
const fakeClaudeScript = `#!/bin/sh
case "$1" in
--version) echo "2.1.300 (Claude Code)"; exit 0 ;;
auth) echo "{\"loggedIn\":true,\"email\":\"${CLAUDE_CONFIG_DIR:-default}\"}"; exit 0 ;;
esac
id=control
for a in "$@"; do case "$a" in --session-id=*) id=${a#--session-id=} ;; --resume=*) [ $id = control ] && id=${a#--resume=} ;; esac; done
echo "$id|$ANTIGEM_CLAUDE_ACCOUNT|$CLAUDE_CONFIG_DIR|$ANTHROPIC_CONFIG_DIR" >> "$HOME/started"
[ -f "$HOME/slow-exit" ] && trap '' INT
while read -r line; do
  case "$line" in
  *'"type":"user"'*)
    d="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/-p"; mkdir -p "$d"
    echo '{"type":"user","uuid":"u1","cwd":"/","message":{"role":"user","content":"hello"}}' >> "$d/$id.jsonl"
    echo '{"type":"result"}' ;;
  *get_usage*|*initialize*)
    r=${line#*request_id\":\"}; r=${r%%\"*}
    echo "{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"$r\",\"response\":{\"dir\":\"$CLAUDE_CONFIG_DIR\"}}}" ;;
  esac
done
[ -f "$HOME/slow-exit" ] && sleep 1
`

const (
	chatA = "11111111-2222-3333-4444-aaaaaaaaaaaa"
	chatB = "11111111-2222-3333-4444-bbbbbbbbbbbb"
	chatC = "11111111-2222-3333-4444-cccccccccccc"
	chatD = "11111111-2222-3333-4444-dddddddddddd"
)

func accountManager(t *testing.T) *Manager {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the CLI")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"CLAUDE_CONFIG_DIR", "ANTHROPIC_CONFIG_DIR", accountEnv} {
		t.Setenv(name, "") // restored after the test
		os.Unsetenv(name)
	}
	write(t, filepath.Join(home, "bin", "claude"), fakeClaudeScript)
	if err := os.Chmod(filepath.Join(home, "bin", "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &Manager{HomeDir: home, DefaultCwd: home, BinPath: filepath.Join(home, "bin", "claude")}
	t.Cleanup(func() {
		for _, s := range m.sessions {
			s.KillAndWait(5 * time.Second)
		}
	})
	return m
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, m *Manager, method, path, body string) map[string]interface{} {
	t.Helper()
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(method, "/api/claude"+path, strings.NewReader(body)))
	var out map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, w.Body)
	}
	return out
}

func mustCall(t *testing.T, m *Manager, method, path, body string) map[string]interface{} {
	t.Helper()
	out := call(t, m, method, path, body)
	if out["success"] != true {
		t.Fatalf("%s %s: %v", method, path, out["error"])
	}
	return out
}

func activeName(t *testing.T, m *Manager) string {
	t.Helper()
	for _, a := range mustCall(t, m, "GET", "/accounts", "")["accounts"].([]interface{}) {
		if a := a.(map[string]interface{}); a["active"] == true {
			return a["name"].(string)
		}
	}
	return ""
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out: " + what)
}

// started returns the account columns of the fake CLI's last start for a chat.
func started(t *testing.T, m *Manager, id string) (out []string) {
	t.Helper()
	eventually(t, "the CLI starts for "+id, func() bool {
		data, _ := os.ReadFile(filepath.Join(m.HomeDir, "started"))
		for _, l := range strings.Split(string(data), "\n") {
			if rest, ok := strings.CutPrefix(l, id+"|"); ok {
				out = strings.Split(rest, "|")
			}
		}
		return out != nil
	})
	return out
}

// prompt sends a message and waits until its turn is over.
func prompt(t *testing.T, m *Manager, id string) {
	t.Helper()
	s := m.Session(id)
	if err := s.Write([]byte(`{"type":"user","message":{"role":"user","content":"hello"}}`)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the turn ends", func() bool { return !s.State().Busy })
}

func TestNoAccountsLeavesClaudeAsItWas(t *testing.T) {
	m := accountManager(t)
	prompt(t, m, chatA)
	if got := started(t, m, chatA); !slices.Equal(got, []string{"default", "", ""}) {
		t.Fatalf("started with %v", got)
	}
	if m.ProjectsDir() != filepath.Join(m.HomeDir, ".claude", "projects") || m.settingsPath() != filepath.Join(m.HomeDir, ".claude", "settings.json") {
		t.Fatal("the default folders moved")
	}
	list := mustCall(t, m, "GET", "/accounts", "")["accounts"].([]interface{})
	if len(list) != 1 || activeName(t, m) != "default" {
		t.Fatalf("accounts: %v", list)
	}
	if _, err := os.Stat(m.accountsDir()); !os.IsNotExist(err) {
		t.Fatal("reading created the accounts folder")
	}
	if d, err := m.ActiveConfigDir(); d != "" || err != nil {
		t.Fatalf("ActiveConfigDir = %q, %v", d, err)
	}
}

func TestChatsStayOnTheirAccount(t *testing.T) {
	m := accountManager(t)
	work := filepath.Join(m.accountsDir(), "work")
	inWork := []string{"work", work, filepath.Join(work, "anthropic")}

	prompt(t, m, chatA)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	if activeName(t, m) != "work" {
		t.Fatal("a new account is not active")
	}
	prompt(t, m, chatB)
	if got := started(t, m, chatB); !slices.Equal(got, inWork) {
		t.Fatalf("the new chat started with %v", got)
	}

	// a chat of the other account, continued by a new process while work is active
	m.Session(chatA).KillAndWait(5 * time.Second)
	_ = os.Remove(filepath.Join(m.HomeDir, "started"))
	prompt(t, m, chatA)
	if got := started(t, m, chatA); !slices.Equal(got, []string{"default", "", ""}) {
		t.Fatalf("the old chat moved to %v", got)
	}
	// a copy of it too, though it starts while work is active
	m.Session(chatC).Configure(SpawnOptions{ForkFrom: chatA})
	if err := m.Session(chatC).Write([]byte(`{"type":"control_request","request_id":"r","request":{"subtype":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := started(t, m, chatC); got[0] != "default" {
		t.Fatalf("the copy started with %v", got)
	}

	accounts := map[string]string{}
	for _, s := range m.ListSessions() {
		accounts[s.ID] = s.Account
	}
	if len(accounts) != 2 || accounts[chatA] != "" || accounts[chatB] != "work" {
		t.Fatalf("chat list: %v", accounts)
	}
}

func TestChatWithoutAMessageFollowsTheActiveAccount(t *testing.T) {
	m := accountManager(t)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	// the app starts a new chat's process before its first prompt
	s := m.Session(chatA)
	if err := s.Write([]byte(`{"type":"control_request","request_id":"r","request":{"subtype":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := started(t, m, chatA); got[0] != "default" {
		t.Fatalf("started with %v", got)
	}
	mustCall(t, m, "POST", "/accounts/use", `{"name":"work"}`)
	if s.State().Live {
		t.Fatal("the process of the account used before is still running")
	}
	prompt(t, m, chatA)
	if got := started(t, m, chatA); got[0] != "work" {
		t.Fatalf("the first prompt went to %v", got)
	}
}

func TestMissingAccountStopsInsteadOfUsingAnother(t *testing.T) {
	m := accountManager(t)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	if err := os.RemoveAll(filepath.Join(m.accountsDir(), "work")); err != nil {
		t.Fatal(err)
	}
	if err := m.Session(chatA).Write([]byte(firstPrompt)); err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("a chat started anyway: %v", err)
	}
	for _, c := range [][3]string{{"GET", "/usage", ""}, {"GET", "/info", ""}, {"POST", "/auth/login", "{}"}, {"POST", "/auth/logout", "{}"},
		{"PUT", "/settings", `{"settings":{"model":"opus"}}`}, {"PUT", "/memory?scope=user", `{"content":"x"}`}, {"GET", "/mcp", ""}} {
		if out := call(t, m, c[0], c[1], c[2]); out["success"] == true || !strings.Contains(out["error"].(string), "no longer exists") {
			t.Fatalf("%s %s: %v", c[0], c[1], out)
		}
	}
	if st := mustCall(t, m, "GET", "/status", ""); st["auth"] != nil || !strings.Contains(st["auth_error"].(string), "no longer exists") {
		t.Fatalf("status: %v", st)
	}
	if _, err := os.Stat(filepath.Join(m.HomeDir, "started")); !os.IsNotExist(err) {
		t.Fatal("the CLI was started")
	}
	if _, err := os.Stat(filepath.Join(m.accountsDir(), "work")); !os.IsNotExist(err) {
		t.Fatal("the missing account's folder came back")
	}
	if activeName(t, m) != "" {
		t.Fatal("another account became active")
	}
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	prompt(t, m, chatA)
}

func TestUsageAndStatusBelongToTheActiveAccount(t *testing.T) {
	m := accountManager(t)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	work := filepath.Join(m.accountsDir(), "work")
	dir := func(path, key string) interface{} {
		return mustCall(t, m, "GET", path, "")[key].(map[string]interface{})["dir"]
	}
	if dir("/usage", "usage") != work || dir("/info", "info") != work {
		t.Fatal("not asked as the active account")
	}
	if st := mustCall(t, m, "GET", "/status", ""); st["account"] != "work" || st["auth"].(map[string]interface{})["email"] != work {
		t.Fatalf("status: %v", st)
	}
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	if dir("/usage", "usage") != "" || dir("/info", "info") != "" {
		t.Fatal("the other account's cached answer")
	}
}

func TestNewAccountCopiesTheSetupButNoSignIn(t *testing.T) {
	m := accountManager(t)
	home := func(p string) string { return filepath.Join(m.HomeDir, p) }
	write(t, home(".claude/settings.json"), `{"model":"opus","apiKeyHelper":"cat key","env":{"ANTHROPIC_API_KEY":"k","ANTHROPIC_BASE_URL":"u","CLAUDE_CODE_USE_BEDROCK":"1","API_TIMEOUT_MS":"9"},
		"enabledPlugins":{"a@market":true,"b@skills-dir":false},"extraKnownMarketplaces":{"market":{}}}`)
	write(t, home(".claude/CLAUDE.md"), "rules")
	write(t, home(".claude/skills/one/SKILL.md"), "one")
	write(t, home(".agents/skills/two/SKILL.md"), "two")
	if err := os.Symlink("../../.agents/skills/two", home(".claude/skills/two")); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink("nowhere", home(".claude/skills/broken"))
	write(t, home(".claude/.credentials.json"), "secret")
	write(t, home(".claude/projects/-p/"+chatA+".jsonl"), "{}")
	write(t, home(".claude.json"), `{"oauthAccount":{"emailAddress":"me@example.com","organizationName":"Mine"},"primaryApiKey":"secret","mcpServers":{"phone":{"url":"http://x"}},"projects":{}}`)

	list := mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)["accounts"].([]interface{})
	first, second := list[0].(map[string]interface{}), list[1].(map[string]interface{})
	if first["email"] != "me@example.com" || first["organization"] != "Mine" || first["signed_in"] != true || first["path"] != "~/.claude" ||
		second["name"] != "work" || second["signed_in"] != false || second["email"] != nil || second["path"] != "~/.claude-accounts/work" {
		t.Fatalf("accounts: %v", list)
	}

	work := filepath.Join(m.accountsDir(), "work")
	var settings map[string]interface{}
	data, _ := os.ReadFile(filepath.Join(work, "settings.json"))
	_ = json.Unmarshal(data, &settings)
	got, _ := json.Marshal(settings)
	if string(got) != `{"enabledPlugins":{"b@skills-dir":false},"env":{"API_TIMEOUT_MS":"9"},"model":"opus"}` {
		t.Fatalf("settings: %s", got)
	}
	for file, want := range map[string]string{"CLAUDE.md": "rules", "skills/one/SKILL.md": "one", "skills/two/SKILL.md": "two"} {
		if data, _ := os.ReadFile(filepath.Join(work, file)); string(data) != want {
			t.Fatalf("%s = %q", file, data)
		}
	}
	data, _ = os.ReadFile(filepath.Join(work, ".claude.json"))
	if !strings.Contains(string(data), "http://x") || strings.Contains(string(data), "secret") || strings.Contains(string(data), "me@example.com") {
		t.Fatalf("state: %s", data)
	}
	var names []string
	entries, _ := os.ReadDir(work)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{".claude.json", "CLAUDE.md", "settings.json", "skills"}) {
		t.Fatalf("copied %v", names)
	}
	if fi, err := os.Stat(work); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the account's folder is not private: %v", fi.Mode())
	}
	// Settings and the device ID editor now change the new account only
	mustCall(t, m, "PUT", "/memory?scope=user", `{"content":"work rules"}`)
	mustCall(t, m, "POST", "/mcp/device-id", `{"name":"phone","scope":"user","url":"http://x","deviceId":"d1"}`)
	for file, has := range map[string]bool{".claude/CLAUDE.md": false, ".claude.json": false, ".claude-accounts/work/CLAUDE.md": true, ".claude-accounts/work/.claude.json": true} {
		data, _ := os.ReadFile(home(file))
		if changed := strings.Contains(string(data), "work rules") || strings.Contains(string(data), "d1"); changed != has {
			t.Fatalf("%s: %s", file, data)
		}
	}
}

func TestPromptDuringASwitchIsNotLost(t *testing.T) {
	m := accountManager(t)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	write(t, filepath.Join(m.HomeDir, "slow-exit"), "")
	s := m.Session(chatA)
	if err := s.Write([]byte(`{"type":"control_request","request_id":"r","request":{"subtype":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	started(t, m, chatA)
	switched := make(chan error, 1)
	go func() { switched <- m.useAccount("work") }()
	eventually(t, "the old process is being stopped", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.quietExit
	})
	prompt(t, m, chatA)
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if got := accountOf(m.accounts(), m.FindTranscript(chatA)).name; got != "work" {
		t.Fatalf("the prompt went to %q", got)
	}
}

func TestSignInVariablesStayWithTheDefaultAccount(t *testing.T) {
	m := accountManager(t)
	base := []string{"PATH=/bin", "ANTHROPIC_API_KEY=k", "CLAUDE_CODE_OAUTH_TOKEN=t", "ANTHROPIC_BASE_URL=http://x", "CLAUDE_CODE_USE_BEDROCK=1", "MY_KEY=v"}
	if got := m.defaultAccount().env(base); !slices.Equal(got, append(slices.Clone(base), accountEnv+"=default")) {
		t.Fatalf("default account: %v", got)
	}
	work := m.namedAccount("work")
	want := []string{"PATH=/bin", "MY_KEY=v", accountEnv + "=work", "CLAUDE_CONFIG_DIR=" + work.dir, "ANTHROPIC_CONFIG_DIR=" + filepath.Join(work.dir, "anthropic")}
	if got := work.env(base); !slices.Equal(got, want) {
		t.Fatalf("added account: %v", got)
	}
}

func TestConsoleSignInIsListed(t *testing.T) {
	m := accountManager(t)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	for i, dir := range []string{filepath.Join(m.HomeDir, ".config", "anthropic"), filepath.Join(m.accountsDir(), "work", "anthropic")} {
		for before := range 2 {
			acc := mustCall(t, m, "GET", "/accounts", "")["accounts"].([]interface{})[i].(map[string]interface{})
			if acc["signed_in"] != (before == 1) {
				t.Fatalf("with the sign-in stored %v: %v", before == 1, acc)
			}
			write(t, filepath.Join(dir, "credentials", "default.json"), "{}")
		}
	}
}

func TestRemovalForgetsOnlyTheAccountsOwnChats(t *testing.T) {
	m := accountManager(t)
	prompt(t, m, chatA)
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	prompt(t, m, chatB)
	work := filepath.Join(m.accountsDir(), "work", "projects", "-p")
	// a chat that is in both folders (copied by hand), and a subagent
	write(t, filepath.Join(work, chatA+".jsonl"), "{}")
	write(t, filepath.Join(work, chatB, "subagents", "agent-a1.jsonl"), `{"type":"user","isSidechain":true,"message":{"role":"user","content":"x"}}`)
	for _, s := range m.ListSessions() {
		if want := map[bool]string{true: "", false: "work"}[s.ID == chatA]; s.Account != want {
			t.Fatalf("%s is listed under %q", s.ID, s.Account)
		}
	}
	for _, id := range []string{chatA, chatB} {
		write(t, filepath.Join(m.attachmentsRoot(), id, "photo.png"), "x")
		write(t, filepath.Join(m.rewindsDir(), id+".json"), "{}")
		if err := m.SetSessionArchived(id, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.RenameSession("agent-a1", "mine"); err != nil {
		t.Fatal(err)
	}
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	mustCall(t, m, "POST", "/accounts/remove", `{"name":"work"}`)
	for id, kept := range map[string]bool{chatA: true, chatB: false} {
		_, attached := os.Stat(filepath.Join(m.attachmentsRoot(), id))
		_, rewind := os.Stat(filepath.Join(m.rewindsDir(), id+".json"))
		_, archived := m.ArchivedSessions()[id]
		if (attached == nil) != kept || (rewind == nil) != kept || archived != kept {
			t.Fatalf("%s: attachments %v, rewind %v, archived %v; kept should be %v", id, attached, rewind, archived, kept)
		}
	}
	if titles := m.subagentTitles(); len(titles) != 0 {
		t.Fatalf("subagent titles left: %v", titles)
	}
}

func TestAccountNamesAndRemoval(t *testing.T) {
	m := accountManager(t)
	for _, bad := range []string{"", " ", "default", "Default", "../x", "a/b", ".hidden", "-x", "a b", strings.Repeat("a", 33)} {
		body, _ := json.Marshal(map[string]string{"name": bad})
		for _, action := range []string{"add", "remove"} {
			if out := call(t, m, "POST", "/accounts/"+action, string(body)); out["success"] == true {
				t.Fatalf("%s %q was accepted", action, bad)
			}
		}
	}
	mustCall(t, m, "POST", "/accounts/add", `{"name":"work"}`)
	for path, body := range map[string]string{"/accounts/add": `{"name":"WORK"}`, "/accounts/use": `{"name":"home"}`, "/accounts/remove": `{"name":"work"}`} {
		if out := call(t, m, "POST", path, body); out["success"] == true {
			t.Fatalf("%s %s was accepted", path, body) // the last one: it is active
		}
	}
	prompt(t, m, chatB)
	prompt(t, m, chatD)
	mustCall(t, m, "POST", "/accounts/use", `{"name":"default"}`)
	prompt(t, m, chatA)

	s := m.Session(chatB)
	s.mu.Lock()
	s.pendingTurns = 1
	s.mu.Unlock()
	if out := call(t, m, "POST", "/accounts/remove", `{"name":"work"}`); out["success"] == true {
		t.Fatal("removed under a running reply")
	}
	s.mu.Lock()
	s.pendingTurns = 0
	s.mu.Unlock()
	list := mustCall(t, m, "POST", "/accounts/remove", `{"name":"work"}`)["accounts"].([]interface{})
	if len(list) != 1 || activeName(t, m) != "default" || s.State().Live || m.Existing(chatB) != nil || m.Existing(chatA) == nil {
		t.Fatalf("after removal: %v", list)
	}
	if _, err := os.Stat(filepath.Join(m.accountsDir(), "work")); !os.IsNotExist(err) {
		t.Fatal("the folder is still there")
	}
	if m.FindTranscript(chatA) == "" {
		t.Fatal("the other account's chat is gone")
	}
}
