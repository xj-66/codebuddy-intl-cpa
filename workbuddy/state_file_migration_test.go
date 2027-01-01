package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestWorkbuddyStateMigratesLegacyJSONAndKeepsBackup(t *testing.T) {
	dir := useTempStateDir(t)
	legacyPath := filepath.Join(dir, mmLegacyStateFileName)
	reset := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	want := wbStateFile{
		Realm:        map[string]mmSettings{realmGlobal: {Disabled: []string{"blocked-model"}, Custom: []mmCustomModel{{ID: "custom-model", Name: "Custom"}}}},
		Update:       mmUpdateState{SeenVersion: "0.10.0-fork.5"},
		TrialClaimed: map[string]bool{"auth-a": true},
		FreeModelLimits: map[string]freeModelLimit{"global:uid-a:" + freeFlashModel: {
			FreeUntil: reset, Free429At: reset.Add(-time.Minute),
		}},
		ExcludedModels: []string{"glm-5.3"},
	}
	raw, err := json.MarshalIndent(&want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	got, err := loadState()
	if err != nil {
		t.Fatalf("loadState migration: %v", err)
	}
	if got.Update.SeenVersion != want.Update.SeenVersion || !got.TrialClaimed["auth-a"] ||
		len(got.ExcludedModels) != 1 || len(got.Realm[realmGlobal].Disabled) != 1 ||
		!got.FreeModelLimits["global:uid-a:"+freeFlashModel].Free429At.Equal(reset.Add(-time.Minute)) {
		t.Fatalf("legacy state not preserved: %+v", got)
	}
	if filepath.Ext(wbStatePath()) == ".json" {
		t.Fatalf("canonical state still looks like a CPA auth file: %s", wbStatePath())
	}
	if _, err := os.Stat(wbStatePath()); err != nil {
		t.Fatalf("new state file missing: %v", err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy JSON still in auth scan path: %v", err)
	}
	if _, err := os.Stat(legacyPath + ".migrated"); err != nil {
		t.Fatalf("legacy backup missing: %v", err)
	}
}

func TestSessionAffinityMigratesLegacyJSONAndKeepsBindings(t *testing.T) {
	resetChatSessions(t)
	dir := wbDataDir()
	legacyPath := filepath.Join(dir, legacySessionAffinityFileName)
	expires := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	want := persistedSessionStore{Version: 1, Bindings: map[string]persistedSessionBinding{
		"0123456789abcdef": {Account: "global:uid-a", ExpiresAt: expires},
	}}
	raw, err := json.MarshalIndent(&want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	chatSessions.mu.Lock()
	chatSessions.loaded = false
	chatSessions.entries = make(map[string]sessionBinding)
	chatSessions.version = 0
	chatSessions.ensureLoadedLocked()
	entry, ok := chatSessions.entries["0123456789abcdef"]
	chatSessions.mu.Unlock()
	if !ok || entry.account != "global:uid-a" || !entry.expires.Equal(expires) {
		t.Fatalf("session affinity binding not preserved: %+v present=%v", entry, ok)
	}
	if filepath.Ext(sessionAffinityPath()) == ".json" {
		t.Fatalf("session affinity still looks like a CPA auth file: %s", sessionAffinityPath())
	}
	if _, err := os.Stat(sessionAffinityPath()); err != nil {
		t.Fatalf("new session affinity file missing: %v", err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy session JSON still in auth scan path: %v", err)
	}
	if _, err := os.Stat(legacyPath + ".migrated"); err != nil {
		t.Fatalf("legacy session backup missing: %v", err)
	}
}

func TestSessionAffinityStartupMigrationDoesNotNeedFirstChat(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKBUDDY_DATA_DIR", dir)
	legacyPath := filepath.Join(dir, legacySessionAffinityFileName)
	want := persistedSessionStore{Version: 1, Bindings: map[string]persistedSessionBinding{
		"fedcba9876543210": {Account: "global:uid-b", ExpiresAt: time.Now().Add(30 * time.Minute).UTC()},
	}}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	migrateLegacySessionAffinityFile()
	if _, err := os.Stat(sessionAffinityPath()); err != nil {
		t.Fatalf("startup migration did not create .state file: %v", err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("startup migration left legacy JSON in auth scan path: %v", err)
	}
	if _, err := os.Stat(legacyPath + ".migrated"); err != nil {
		t.Fatalf("startup migration did not preserve a backup: %v", err)
	}
}

func TestAuthDataDirIgnoresStateFilesReportedAsCredentials(t *testing.T) {
	authDir := filepath.Join(string(filepath.Separator), "root", ".cli-proxy-api")
	files := []pluginapi.HostAuthFileEntry{
		{Path: filepath.Join(authDir, ".codebuddy_data", legacySessionAffinityFileName)},
		{Path: filepath.Join(authDir, ".codebuddy_data", mmLegacyStateFileName)},
		{Path: filepath.Join(authDir, "real-account.json")},
	}
	if got := authDataDirFromHostFiles(files); got != authDir {
		t.Fatalf("authDataDirFromHostFiles() = %q, want %q", got, authDir)
	}
	if got := authDataDirFromHostFiles(files[:2]); got != "" {
		t.Fatalf("state-only list produced auth dir %q", got)
	}
}

func TestLegacyStateMigrationFindsCPAPathWithDataDirOverride(t *testing.T) {
	authDir := t.TempDir()
	legacyDir := filepath.Join(authDir, ".codebuddy_data")
	if err := os.MkdirAll(legacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacyStatePath := filepath.Join(legacyDir, mmLegacyStateFileName)
	legacyAffinityPath := filepath.Join(legacyDir, legacySessionAffinityFileName)
	wantState := wbStateFile{ExcludedModels: []string{"legacy-exclusion"}, TrialClaimed: map[string]bool{"legacy-account": true}}
	rawState, err := json.Marshal(wantState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyStatePath, rawState, 0600); err != nil {
		t.Fatal(err)
	}
	wantAffinity := persistedSessionStore{Version: 1, Bindings: map[string]persistedSessionBinding{
		"0123456789abcdef": {Account: "global:uid-legacy", ExpiresAt: time.Now().Add(30 * time.Minute).UTC()},
	}}
	rawAffinity, err := json.Marshal(wantAffinity)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyAffinityPath, rawAffinity, 0600); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	t.Setenv("WORKBUDDY_DATA_DIR", stateDir)
	resetModelsConfigCaches()
	t.Cleanup(resetModelsConfigCaches)
	previousHostCall := hostCallFn
	hostCallFn = func(method string, _ []byte) ([]byte, error) {
		if method != "host.auth.list" {
			return nil, errors.New("unexpected host call")
		}
		return okEnvelope(rpcHostAuthListResponse{Files: []pluginapi.HostAuthFileEntry{
			{Name: mmLegacyStateFileName, Path: legacyStatePath},
			{Name: "workbuddy-legacy-account.json", Path: filepath.Join(authDir, "workbuddy-legacy-account.json")},
		}})
	}
	t.Cleanup(func() { hostCallFn = previousHostCall })

	got, err := loadState()
	if err != nil {
		t.Fatalf("loadState from CPA-reported legacy path: %v", err)
	}
	if len(got.ExcludedModels) != 1 || got.ExcludedModels[0] != "legacy-exclusion" || !got.TrialClaimed["legacy-account"] {
		t.Fatalf("migrated model state lost fields: %#v", got)
	}
	if _, err := os.Stat(filepath.Join(stateDir, mmStateFileName)); err != nil {
		t.Fatalf("model state was not written in configured data dir: %v", err)
	}
	migrateLegacySessionAffinityFile()
	if _, err := os.Stat(sessionAffinityPath()); err != nil {
		t.Fatalf("session affinity was not written in configured data dir: %v", err)
	}
	for _, legacy := range []string{legacyStatePath, legacyAffinityPath} {
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			t.Fatalf("legacy JSON still present at %s: %v", filepath.Base(legacy), err)
		}
		if _, err := os.Stat(legacy + ".migrated"); err != nil {
			t.Fatalf("legacy backup missing for %s: %v", filepath.Base(legacy), err)
		}
	}
}
