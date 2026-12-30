package claude

// Claude accounts.
//
// Claude Code keeps everything that belongs to one sign-in in its config folder: the login, settings, MCP servers,
// skills and chats. CLAUDE_CONFIG_DIR points the CLI at another folder, so every added account gets one of its own:
// ~/.claude-accounts/<name>. The first account ("default") stays ~/.claude, started exactly as before accounts existed.
//
// One account is active (its name in ~/.claude-accounts/.default; no file = default): new chats, sign-in, usage and the
// Settings pages use it. A chat stays on the account whose folder holds its transcript, so changing the active account
// never moves a running or an older chat to another one.
//
// Accounts are never changed by themselves. When the active account's folder is gone, everything that needs an account
// stops with an error instead of quietly using another person's or company's sign-in.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"gemini-server/pkg/cliutil"
)

const (
	defaultAccountName = "default"
	accountsDirName    = ".claude-accounts"
	activeAccountFile  = ".default"
	// accountEnv names the account of a process the bridge started. The app's `claude` launcher picks the active
	// account when it is missing (a terminal), and must not when the bridge already chose one.
	accountEnv = "ANTIGEM_CLAUDE_ACCOUNT"
)

var accountNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// account is one Claude sign-in: its config folder and the state file the CLI keeps next to (default) or in it.
type account struct {
	name      string
	dir       string
	stateFile string
}

func (a account) isDefault() bool     { return a.name == defaultAccountName }
func (a account) projectsDir() string { return filepath.Join(a.dir, "projects") }

// env is [base] for a process of this account. A Console sign-in is stored outside CLAUDE_CONFIG_DIR (in
// ANTHROPIC_CONFIG_DIR, ~/.config/anthropic), so an added account needs both: with only the first, it would use the
// default account's Console sign-in. The CLI also puts a key or token from a variable ahead of the account's sign-in, so
// those of the user (Settings > Environment variables) stay with the default account; custom providers do not need them,
// their key comes with --settings.
func (a account) env(base []string) []string {
	set := []string{accountEnv + "=" + a.name}
	if !a.isDefault() {
		set = append(set, "CLAUDE_CONFIG_DIR="+a.dir, "ANTHROPIC_CONFIG_DIR="+filepath.Join(a.dir, "anthropic"))
	}
	out := make([]string, 0, len(base)+len(set))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		replaced := false
		for _, s := range set {
			replaced = replaced || strings.HasPrefix(s, key+"=")
		}
		if !replaced && (a.isDefault() || !isSignInVariable(key)) {
			out = append(out, entry)
		}
	}
	return append(out, set...)
}

func (m *Manager) accountsDir() string { return filepath.Join(m.HomeDir, accountsDirName) }

func (m *Manager) defaultAccount() account {
	return account{name: defaultAccountName, dir: filepath.Join(m.HomeDir, ".claude"), stateFile: filepath.Join(m.HomeDir, ".claude.json")}
}

func (m *Manager) namedAccount(name string) account {
	dir := filepath.Join(m.accountsDir(), name)
	return account{name: name, dir: dir, stateFile: filepath.Join(dir, ".claude.json")}
}

// findAccount returns the account called name. The error case still names a folder that does not exist, so a caller that
// only reads finds nothing there.
func (m *Manager) findAccount(name string) (account, error) {
	if name == defaultAccountName {
		return m.defaultAccount(), nil
	}
	if !accountNameRe.MatchString(name) {
		return m.namedAccount(".missing"), fmt.Errorf("%q is not a Claude account name", name)
	}
	a := m.namedAccount(name)
	if fi, err := os.Stat(a.dir); err != nil || !fi.IsDir() {
		return a, fmt.Errorf("the Claude account %q no longer exists: choose an account in Settings > Claude Code > Account & CLI", name)
	}
	return a, nil
}

// activeAccount is the account new chats and Settings use.
func (m *Manager) activeAccount() (account, error) {
	data, err := os.ReadFile(filepath.Join(m.accountsDir(), activeAccountFile))
	if errors.Is(err, os.ErrNotExist) {
		return m.defaultAccount(), nil
	}
	if err != nil {
		return m.namedAccount(".missing"), fmt.Errorf("could not read which Claude account is active: %w", err)
	}
	return m.findAccount(strings.TrimSpace(string(data)))
}

// configDir is the active account's config folder (requests that need one were refused before when it is missing).
func (m *Manager) configDir() string {
	a, _ := m.activeAccount()
	return a.dir
}

// ActiveConfigDir is the config folder of an added account that is active, "" for the default one.
func (m *Manager) ActiveConfigDir() (string, error) {
	a, err := m.activeAccount()
	if err != nil || a.isDefault() {
		return "", err
	}
	return a.dir, nil
}

// accounts lists every account, the default one first.
func (m *Manager) accounts() []account {
	out := []account{m.defaultAccount()}
	entries, _ := os.ReadDir(m.accountsDir()) // sorted by name
	for _, e := range entries {
		if strings.EqualFold(e.Name(), defaultAccountName) {
			continue
		}
		if a, err := m.findAccount(e.Name()); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// globProjects matches a pattern below the projects folder of every account.
func (m *Manager) globProjects(pattern ...string) []string {
	var out []string
	for _, a := range m.accounts() {
		matches, _ := filepath.Glob(filepath.Join(append([]string{a.projectsDir()}, pattern...)...))
		out = append(out, matches...)
	}
	return out
}

// accountOf is the account of list (the default one first) whose folder holds path, a file globProjects found.
func accountOf(list []account, path string) account {
	for _, a := range list {
		if strings.HasPrefix(path, a.dir+string(filepath.Separator)) {
			return a
		}
	}
	return list[0]
}

// accountLocked decides which account the session's next process runs on: the one that holds its transcript, the one of
// the chat it is copied from, the one it already started on, and only then the active one.
func (s *Session) accountLocked(transcript string) (account, error) {
	if transcript == "" && s.opts.ForkFrom != "" {
		transcript = s.mgr.FindTranscript(s.opts.ForkFrom)
	}
	if transcript != "" {
		return accountOf(s.mgr.accounts(), transcript), nil
	}
	if s.account != "" {
		return s.mgr.findAccount(s.account)
	}
	return s.mgr.activeAccount()
}

// releaseEmptyChats lets chats without a message follow a change of the active account. The app starts a chat's process
// before its first prompt, so without this that prompt would still go to the account that was active before.
func (m *Manager) releaseEmptyChats() {
	var wg sync.WaitGroup
	for _, s := range m.allSessions() {
		s.mu.Lock()
		// decided and marked in one step: a prompt sent from here on waits for the new process (Write)
		release := s.account != "" && s.pendingTurns == 0 && m.FindTranscript(s.ID) == ""
		live := s.cmd != nil
		if release {
			s.account, s.quietExit = "", live
		}
		s.mu.Unlock()
		if release && live {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.KillAndWait(6 * time.Second)
			}()
		}
	}
	wg.Wait()
}

func (m *Manager) allSessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	return all
}

// --- HTTP ------------------------------------------------------------------------------------------

type accountInfo struct {
	Name         string `json:"name"`
	Active       bool   `json:"active"`
	SignedIn     bool   `json:"signed_in"`
	Email        string `json:"email,omitempty"`
	Organization string `json:"organization,omitempty"`
	// Path is the account's config folder with the home folder as "~".
	Path string `json:"path"`
}

// describe reads who is signed in from the CLI's state file: starting the CLI for every account takes seconds each on a
// phone. The active account's own status (GET /status) asks the CLI.
func (m *Manager) describe(a account) accountInfo {
	info := accountInfo{Name: a.name, Path: cliutil.DisplayPath(m.HomeDir, "", a.dir)}
	var state struct {
		OauthAccount *struct {
			Email        string `json:"emailAddress"`
			Organization string `json:"organizationName"`
		} `json:"oauthAccount"`
		PrimaryAPIKey string `json:"primaryApiKey"`
	}
	if data, err := os.ReadFile(a.stateFile); err == nil {
		_ = json.Unmarshal(data, &state)
	}
	info.SignedIn = state.OauthAccount != nil || state.PrimaryAPIKey != "" || m.hasConsoleSignIn(a)
	if state.OauthAccount != nil {
		info.Email, info.Organization = state.OauthAccount.Email, state.OauthAccount.Organization
	}
	return info
}

// hasConsoleSignIn tells whether a Console sign-in without an API key is stored for the account (see env).
func (m *Manager) hasConsoleSignIn(a account) bool {
	dir := filepath.Join(a.dir, "anthropic")
	if a.isDefault() {
		if dir = os.Getenv("ANTHROPIC_CONFIG_DIR"); dir == "" {
			dir = filepath.Join(m.HomeDir, ".config", "anthropic")
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "credentials", "*.json"))
	return len(files) > 0
}

func (m *Manager) writeAccounts(w http.ResponseWriter) {
	active, err := m.activeAccount()
	resp := map[string]interface{}{"success": true}
	if err != nil {
		resp["active_error"] = err.Error()
	}
	list := []accountInfo{}
	for _, a := range m.accounts() {
		info := m.describe(a)
		info.Active = err == nil && a.name == active.name
		list = append(list, info)
	}
	resp["accounts"] = list
	writeJSON(w, http.StatusOK, resp)
}

// handleAccounts serves GET /api/claude/accounts and POST /api/claude/accounts/{add,use,remove} {"name"}; each POST
// answers with the new list.
func (m *Manager) handleAccounts(w http.ResponseWriter, r *http.Request, action string) {
	if action == "" && r.Method == http.MethodGet {
		m.writeAccounts(w)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"success": false, "error": "GET /accounts or POST /accounts/{add,use,remove}"})
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error": "name required"})
		return
	}
	name := strings.TrimSpace(body.Name)
	m.accountsMu.Lock()
	defer m.accountsMu.Unlock()
	var err error
	switch action {
	case "add":
		err = m.addAccount(name)
	case "use":
		err = m.useAccount(name)
	case "remove":
		err = m.removeAccount(name)
	default:
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"success": false, "error": "unknown account action"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	m.writeAccounts(w)
}

// needsActiveAccount tells the requests that read or write the active account's folder from those that do not (a chat
// has its own account; status, voice and starting a chat report a missing account themselves).
func needsActiveAccount(path string) bool {
	switch path {
	case "/status", "/session", "/commands", "/voice", "/sandbox":
		return false
	}
	for _, prefix := range []string{"/accounts", "/sessions", "/cli", "/attachments", "/auth/login/"} {
		if strings.HasPrefix(path, prefix) {
			return false
		}
	}
	return true
}

// --- changes ----------------------------------------------------------------------------------------

func (m *Manager) useAccount(name string) error {
	if _, err := m.findAccount(name); err != nil {
		return err
	}
	if err := os.MkdirAll(m.accountsDir(), 0o700); err != nil {
		return err
	}
	path := filepath.Join(m.accountsDir(), activeAccountFile)
	if err := os.WriteFile(path+".tmp", []byte(name+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	m.releaseEmptyChats()
	return nil
}

// addAccount creates an account that is not signed in, with a copy of the active account's setup, and makes it active.
func (m *Manager) addAccount(name string) error {
	if !accountNameRe.MatchString(name) {
		return errors.New("an account name has 1 to 32 letters, digits, - or _ and starts with a letter or digit")
	}
	if strings.EqualFold(name, defaultAccountName) {
		return fmt.Errorf("%q is the name of the first account", defaultAccountName)
	}
	entries, _ := os.ReadDir(m.accountsDir())
	for _, e := range entries {
		if strings.EqualFold(e.Name(), name) {
			return fmt.Errorf("there is already an account named %q", e.Name())
		}
	}
	from, err := m.activeAccount()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.accountsDir(), 0o700); err != nil {
		return err
	}
	// built under a name that is no account, so a copy that fails halfway never shows up as one
	tmp, err := os.MkdirTemp(m.accountsDir(), ".new-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := copySetup(from, account{name: name, dir: tmp, stateFile: filepath.Join(tmp, ".claude.json")}); err != nil {
		return fmt.Errorf("could not copy the settings: %w", err)
	}
	if err := os.Rename(tmp, m.namedAccount(name).dir); err != nil {
		return err
	}
	return m.useAccount(name)
}

// removeAccount deletes an added account with its sign-in, settings and chats, and what the bridge keeps for those chats
// outside the account's folder (attached files, rewinds, archive marks).
func (m *Manager) removeAccount(name string) error {
	a, err := m.findAccount(name)
	if err != nil {
		return err
	}
	if a.isDefault() {
		return errors.New("the first account can't be removed; sign out of it instead")
	}
	if active, err := m.activeAccount(); err == nil && strings.EqualFold(active.name, a.name) {
		return errors.New("this account is active: switch to another one first")
	}
	mine, busy := m.sessionsOf(a)
	if busy {
		return errors.New("Claude is still replying in a chat of this account: stop it first")
	}
	m.cancelLogins(func(ls *loginSession) bool { return ls.account == a.name })
	for _, s := range mine {
		// a process writes its transcript when it stops, which would bring the folder back
		s.KillAndWait(6 * time.Second)
		m.Remove(s.ID)
	}
	chats := map[string][]string{} // chat id -> its subagents
	for _, s := range mine {
		chats[s.ID] = nil
	}
	files, _ := filepath.Glob(filepath.Join(a.projectsDir(), "*", "*.jsonl"))
	for _, f := range files {
		chats[strings.TrimSuffix(filepath.Base(f), ".jsonl")] = subagentIDsOf(f)
	}
	if err := cliutil.SafeRemoveAll(m.HomeDir, m.termuxPrefix(), a.dir); err != nil {
		return err
	}
	for id, subagents := range chats {
		// (a folder copied by hand has the same chats as the account it was copied from: those are still there)
		if m.FindTranscript(id) == "" {
			m.forgetChat(id)
			_ = m.forgetSubagentTitles(subagents)
		}
	}
	return nil
}

// sessionsOf returns the sessions this bridge started on account a, and whether one of them is replying.
func (m *Manager) sessionsOf(a account) (out []*Session, busy bool) {
	for _, s := range m.allSessions() {
		s.mu.Lock()
		if s.account == a.name {
			out = append(out, s)
			busy = busy || s.pendingTurns > 0
		}
		s.mu.Unlock()
	}
	return out, busy
}

// notCopied are the settings.json keys a new account does not get: those that decide how Claude signs in (it would run on
// the old account's key) and the marketplaces, whose plugins are not copied.
var notCopied = []string{"apiKeyHelper", "awsAuthRefresh", "awsCredentialExport", "gcpAuthRefresh", "forceLoginMethod",
	"forceLoginOrgUUID", "extraKnownMarketplaces"}

func isSignInVariable(name string) bool {
	return strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE_CODE_USE_") ||
		strings.HasPrefix(name, "CLAUDE_CODE_OAUTH_") || name == "CLAUDE_CONFIG_DIR"
}

// copySetup gives a new account what the user set up for Claude: settings, instructions, skills, commands, agents and
// the MCP servers (the app's own phone tools are among them). Sign-ins, chats, history and plugins stay behind.
func copySetup(from, to account) error {
	if data, err := os.ReadFile(filepath.Join(from.dir, "settings.json")); err == nil {
		var settings map[string]interface{}
		if json.Unmarshal(data, &settings) == nil && settings != nil {
			for _, key := range notCopied {
				delete(settings, key)
			}
			if env, ok := settings["env"].(map[string]interface{}); ok {
				for key := range env {
					if isSignInVariable(key) {
						delete(env, key)
					}
				}
			}
			if plugins, ok := settings["enabledPlugins"].(map[string]interface{}); ok {
				for id := range plugins {
					// the exception: a plugin folder among the skills, which are copied, stays turned off
					if !strings.HasSuffix(id, "@skills-dir") {
						delete(plugins, id)
					}
				}
			}
			if err := writeJSONFile(filepath.Join(to.dir, "settings.json"), settings); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"CLAUDE.md", "skills", "commands", "agents", "output-styles"} {
		if err := copyTree(filepath.Join(from.dir, name), filepath.Join(to.dir, name)); err != nil {
			return err
		}
	}
	var state struct {
		McpServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if data, err := os.ReadFile(from.stateFile); err == nil && json.Unmarshal(data, &state) == nil && len(state.McpServers) > 0 {
		return writeJSONFile(to.stateFile, state)
	}
	return nil
}

// copyTree copies a file or folder; nothing to do when it is not there. A link becomes a link to the same file, by its
// full path: skill installers use relative links, which would lead nowhere from another folder.
func copyTree(from, to string) error {
	if real, err := filepath.EvalSymlinks(from); err == nil {
		from = real
	} else {
		return nil
	}
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(dst, 0o700)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil // it leads nowhere already
			}
			return os.Symlink(target, dst)
		case !d.Type().IsRegular():
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm())
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	})
}
