package auth

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSessionCacheRestoreKeepsLiveBindingsAndOrder(t *testing.T) {
	old := NewSessionCache(time.Hour)
	defer old.Stop()
	old.setSessionAliases("auth-a", "claude", "s1", "claude::s1::opus")
	old.setSessionAliases("auth-b", "claude", "s1", "claude::s1::sonnet")
	old.Set("s2", "auth-c")

	saved := old.Snapshot()
	saved = append(saved, SavedSessionBinding{AuthID: "auth-x", ExpiresAt: time.Now().Add(-time.Second), Aliases: []string{"gone"}})

	next := NewSessionCache(time.Hour)
	defer next.Stop()
	next.Set("s2", "auth-live")
	if restored := next.Restore(saved); restored != 2 {
		t.Fatalf("restored = %d, want 2 (the expired one and the session bound since are skipped)", restored)
	}
	for alias, want := range map[string]string{"claude::s1::opus": "auth-a", "claude::s1::sonnet": "auth-b", "s2": "auth-live"} {
		if got, _ := next.Get(alias); got != want {
			t.Fatalf("%s bound to %q, want %q", alias, got, want)
		}
	}
	if _, ok := next.Get("gone"); ok {
		t.Fatal("expired binding was restored")
	}
	if got := next.latestSessionAuth("s1", map[string]struct{}{"claude": {}}); got != "auth-b" {
		t.Fatalf("latest selection for s1 = %q, want auth-b", got)
	}
}

func TestSetSelectorCarriesSessionBindings(t *testing.T) {
	first := NewSessionAffinitySelector(&RoundRobinSelector{})
	m := NewManager(nil, first, nil)
	first.cache.Set("claude::s1::opus", "auth-a")

	m.SetSelector(NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &QuotaSelector{}, TTL: 2 * time.Hour}))
	if got, _ := m.sessionCache().Get("claude::s1::opus"); got != "auth-a" {
		t.Fatalf("binding after config change = %q, want auth-a", got)
	}
}

func TestSessionBindingsSurviveRestart(t *testing.T) {
	dir := resetPool(t)

	before := NewManager(nil, NewSessionAffinitySelector(&RoundRobinSelector{}), nil)
	before.sessionCache().Set("claude::voice::sonnet", "auth-a")
	if saved, err := before.SaveSessionBindings(); err != nil || saved != 1 {
		t.Fatalf("SaveSessionBindings = %d, %v", saved, err)
	}

	after := NewManager(nil, NewSessionAffinitySelector(&RoundRobinSelector{}), nil)
	if restored, err := after.RestoreSessionBindings(); err != nil || restored != 1 {
		t.Fatalf("RestoreSessionBindings = %d, %v", restored, err)
	}
	if got, _ := after.sessionCache().Get("claude::voice::sonnet"); got != "auth-a" {
		t.Fatalf("binding after restart = %q, want auth-a", got)
	}
	if _, err := os.Stat(filepath.Join(dir, sessionBindingsFile)); err != nil {
		t.Fatalf("bindings file gone after restore, so a crash before the next save loses them: %v", err)
	}
}

func TestSessionBindingsLiveInTheRunStateDir(t *testing.T) {
	state := resetPool(t)
	shared := t.TempDir()
	ConfigurePool(config.PoolConfig{StateDir: state, RunStateDir: shared})

	before := NewManager(nil, NewSessionAffinitySelector(&RoundRobinSelector{}), nil)
	before.sessionCache().Set("claude::voice::sonnet", "auth-a")
	if _, err := before.SaveSessionBindings(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, sessionBindingsFile)); err != nil {
		t.Fatalf("bindings not in the run state dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, sessionBindingsFile)); !os.IsNotExist(err) {
		t.Fatalf("bindings also written to the state dir: %v", err)
	}
}

// A bindings file written by the fork before caller scopes (no callerScope, unscoped aliases)
// still routes an authenticated session to its account after the upgrade.
func TestSessionBindingsFromBeforeCallerScopesSurviveUpgrade(t *testing.T) {
	dir := resetPool(t)
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	// Written by origin/main 29e3d01a2 after a Claude Code session bound to auth-b.
	old := `[{"authId":"auth-a","expiresAt":"` + expires + `","aliases":["claude::claude:other::claude-sonnet-5-5"],"sessionId":"claude:other","provider":"claude"},` +
		`{"authId":"auth-b","expiresAt":"` + expires + `","aliases":["claude::claude:sess-1::claude-sonnet-5-5"],"sessionId":"claude:sess-1","provider":"claude"}]`
	if err := os.WriteFile(filepath.Join(dir, sessionBindingsFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	m := NewManager(nil, selector, nil)
	if restored, err := m.RestoreSessionBindings(); err != nil || restored != 2 {
		t.Fatalf("RestoreSessionBindings = %d, %v", restored, err)
	}

	auths := []*Auth{{ID: "auth-a", Provider: "claude"}, {ID: "auth-b", Provider: "claude"}}
	pick := func() string {
		t.Helper()
		got, err := selector.Pick(context.Background(), "claude", "claude-sonnet-5-5", cliproxyexecutor.Options{
			Headers:  http.Header{"X-Claude-Code-Session-Id": []string{"sess-1"}},
			Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "scope-a"},
		}, auths)
		if err != nil {
			t.Fatal(err)
		}
		return got.ID
	}
	for turn := 1; turn <= 3; turn++ {
		if got := pick(); got != "auth-b" {
			t.Fatalf("turn %d after upgrade picked %q, want the bound auth-b", turn, got)
		}
	}
	for _, saved := range m.sessionCache().Snapshot() {
		if saved.SessionID == "claude:sess-1" && saved.CallerScope != "scope-a" {
			t.Fatalf("binding not re-saved under the caller scope: %+v", saved)
		}
	}
}
