package plugins

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Skills and their switches belong to the Claude account in use (pkg/claude/accounts.go).
func TestClaudeSkillsFollowTheAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	work, dir, missing := filepath.Join(home, ".claude-accounts", "work"), "", error(nil)
	a := &AgentSkills{home: home}
	at := func() string {
		d, err := a.skillsDir("claude")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if at() != filepath.Join(home, ".claude", "skills") {
		t.Fatalf("without accounts: %s", at())
	}
	a.ClaudeConfigDir = func() (string, error) { return dir, missing }
	if at() != filepath.Join(home, ".claude", "skills") {
		t.Fatalf("first account: %s", at())
	}
	dir = work
	if at() != filepath.Join(work, "skills") {
		t.Fatalf("added account: %s", at())
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.setClaudeSkillOff("one", "skill", "one", true); err != nil {
		t.Fatal(err)
	}
	if got := a.withState(t.Context(), "claude", []agentSkill{{ID: "one", Enabled: true}}); got[0].Enabled {
		t.Fatal("the switch was not read back")
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatal("the first account was changed")
	}
	dir, missing = "", errors.New("gone")
	if _, err := a.skillsDir("claude"); err == nil {
		t.Fatal("a missing account's skills went to another folder")
	}
	if err := a.setClaudeSkillOff("one", "skill", "one", true); err == nil {
		t.Fatal("a missing account's switch went to another folder")
	}
}
