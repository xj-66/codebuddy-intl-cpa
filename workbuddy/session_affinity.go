package main

// Soft session affinity is separate from physical-account admission. A session
// prefers its last executing account, but may move to a free peer in the same
// realm when that account has no slot. Never store a client credential or raw
// prompt: keys are SHA-256 digests and values are physical account identities.
// Bindings are persisted next to the other plugin state so a restart (deploy,
// crash, host reload) does not move a conversation and re-write its prompt
// cache. The account gate stays process-local; host routing can still reject a
// request before the executor is invoked.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const sessionBindingTTL = time.Hour
const maxSessionBindings = 4096

// Bindings are persisted so a plugin/host restart does not silently move a
// conversation to another account: on gpt-6-sol and gpt-6.1-sol a cross-account
// move re-writes the whole prompt cache (~20 credits for a 75K-token prefix).
// The file holds only session-key digests and physical account identities.
const sessionAffinityFileName = "session-affinity.state"
const legacySessionAffinityFileName = "session-affinity.json"
const sessionAffinityFlushInterval = 5 * time.Second

type sessionBinding struct {
	account string
	version uint64
	expires time.Time
}

// persistedSessionBinding is the on-disk form. Expiry is stored so a stale
// file cannot resurrect a binding the TTL already retired.
type persistedSessionBinding struct {
	Account   string    `json:"account"`
	ExpiresAt time.Time `json:"expires_at"`
}

type persistedSessionStore struct {
	Version  int                                `json:"version"`
	Bindings map[string]persistedSessionBinding `json:"bindings"`
}

type sessionBindingStore struct {
	mu        sync.Mutex
	entries   map[string]sessionBinding
	version   uint64
	loaded    bool
	dirty     bool
	flushOnce sync.Once
}

var chatSessions = sessionBindingStore{entries: make(map[string]sessionBinding)}

// sessionAffinityPath resolves the persistent binding file next to other
// plugin state. The .state suffix keeps CPA's .json auth-file scanner from
// presenting this internal file as an account credential.
func sessionAffinityPath() string {
	return filepath.Join(wbDataDir(), sessionAffinityFileName)
}

// migrateLegacySessionAffinityFile moves the old JSON filename out of CPA's
// credential scan at plugin configuration time, without starting the affinity
// flush goroutine. The binding contents stay byte-for-byte identical.
func migrateLegacySessionAffinityFile() {
	path := sessionAffinityPath()
	legacy := filepath.Join(wbDataDir(), legacySessionAffinityFileName)
	if _, err := os.Stat(legacy); err != nil {
		return
	}
	if raw, err := os.ReadFile(path); err == nil {
		var current persistedSessionStore
		if json.Unmarshal(raw, &current) != nil {
			guardLogf("session-affinity: canonical state is invalid; leaving legacy JSON backup untouched")
			return
		}
		if err := archiveLegacyStateFile(legacy); err != nil {
			guardLogf("session-affinity: could not archive legacy state file: %v", err)
		}
		return
	} else if !os.IsNotExist(err) {
		guardLogf("session-affinity: could not inspect canonical state file: %v", err)
		return
	}
	raw, err := os.ReadFile(legacy)
	if err != nil {
		guardLogf("session-affinity: could not read legacy state file: %v", err)
		return
	}
	var parsed persistedSessionStore
	if json.Unmarshal(raw, &parsed) != nil {
		guardLogf("session-affinity: legacy state is invalid; leaving JSON backup untouched")
		return
	}
	if err := atomicWriteFile(path, raw); err != nil {
		guardLogf("session-affinity: could not migrate legacy state file: %v", err)
		return
	}
	if err := archiveLegacyStateFile(legacy); err != nil {
		guardLogf("session-affinity: migration succeeded but legacy backup could not be renamed: %v", err)
	}
}

// ensureLoadedLocked restores persisted bindings once, dropping expired or
// malformed entries. A missing or corrupt file is ignored: the next bind
// rewrites it.
func (s *sessionBindingStore) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.flushOnce.Do(func() { go s.flushLoop() })
	path := sessionAffinityPath()
	legacyPath := filepath.Join(wbDataDir(), legacySessionAffinityFileName)
	raw, err := os.ReadFile(path)
	fromLegacy := false
	if os.IsNotExist(err) {
		raw, err = os.ReadFile(legacyPath)
		fromLegacy = err == nil
	}
	if err != nil {
		return
	}
	var file persistedSessionStore
	if json.Unmarshal(raw, &file) != nil {
		return
	}
	now := time.Now()
	for key, entry := range file.Bindings {
		if key == "" || entry.Account == "" || !entry.ExpiresAt.After(now) {
			continue
		}
		if len(s.entries) >= maxSessionBindings {
			break
		}
		s.version++
		s.entries[key] = sessionBinding{account: entry.Account, version: s.version, expires: entry.ExpiresAt}
	}
	if fromLegacy {
		migrated := persistedSessionStore{Version: 1, Bindings: make(map[string]persistedSessionBinding, len(s.entries))}
		for key, entry := range s.entries {
			migrated.Bindings[key] = persistedSessionBinding{Account: entry.account, ExpiresAt: entry.expires}
		}
		out, err := json.MarshalIndent(migrated, "", "  ")
		if err != nil || atomicWriteFile(path, append(out, '\n')) != nil {
			s.dirty = true
			guardLogf("session-affinity: legacy migration failed; keeping JSON backup")
			return
		}
	}
	if _, err := os.Stat(legacyPath); err == nil {
		if err := archiveLegacyStateFile(legacyPath); err != nil {
			guardLogf("session-affinity: could not archive legacy state file: %v", err)
		}
	}
}

// markDirtyLocked schedules a debounced write. Requests never block on disk I/O.
func (s *sessionBindingStore) markDirtyLocked() { s.dirty = true }

func (s *sessionBindingStore) flushLoop() {
	ticker := time.NewTicker(sessionAffinityFlushInterval)
	defer ticker.Stop()
	for range ticker.C {
		s.flush()
	}
}

// flush writes live bindings atomically. Failure is not fatal: the store stays
// dirty and the next tick retries.
func (s *sessionBindingStore) flush() {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	out := persistedSessionStore{Version: 1, Bindings: make(map[string]persistedSessionBinding, len(s.entries))}
	for key, entry := range s.entries {
		if !entry.expires.After(now) {
			continue
		}
		out.Bindings[key] = persistedSessionBinding{Account: entry.account, ExpiresAt: entry.expires}
	}
	s.dirty = false
	s.mu.Unlock()
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	if err := atomicWriteFile(sessionAffinityPath(), raw); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	} else if err := archiveLegacyStateFile(filepath.Join(wbDataDir(), legacySessionAffinityFileName)); err != nil && !os.IsNotExist(err) {
		guardLogf("session-affinity: could not archive legacy state file: %v", err)
	}
}

// The client credential scopes affinity, not account capacity. Without a
// client identity, identical first prompts from different callers must not
// accidentally share a binding. X-Client-Request-Id is intentionally ignored:
// it may rotate every turn. The same stable conversation prefix used for the
// upstream CID is the fallback when a client has no explicit session header.
func requestSessionKey(req pluginapi.ExecutorRequest, upstreamBody []byte, realm string) string {
	if len(upstreamBody) == 0 || realm == "" {
		return ""
	}
	client := strings.TrimSpace(req.Headers.Get("Authorization"))
	if client == "" {
		client = strings.TrimSpace(req.Headers.Get("X-Api-Key"))
	}
	if client == "" {
		client = strings.TrimSpace(req.Headers.Get("Api-Key"))
	}
	if client == "" {
		return ""
	}
	session := strings.TrimSpace(req.Headers.Get("X-Session-ID"))
	if session == "" {
		session = strings.TrimSpace(req.Headers.Get("Session-Id"))
	}
	if session == "" {
		var body struct {
			ConversationID string            `json:"conversation_id"`
			Messages       []json.RawMessage `json:"messages"`
		}
		if json.Unmarshal(upstreamBody, &body) != nil {
			return ""
		}
		if body.ConversationID != "" {
			session = body.ConversationID
		} else if len(body.Messages) > 0 {
			session = stableConversationID(upstreamBody)
		}
	}
	if session == "" {
		return ""
	}
	model := strings.TrimSpace(req.Model)
	// Model-scoped like the host selector: a conversation may use models with
	// different availability. The executing account still must be in the
	// current realm's eligible candidate pool.
	digest := sha256.Sum256([]byte(realm + "\x00" + model + "\x00" + client + "\x00" + session))
	return hex.EncodeToString(digest[:])
}

func (s *sessionBindingStore) preferred(key string, candidates []*failoverCandidate) []*failoverCandidate {
	if key == "" || len(candidates) < 2 {
		return candidates
	}
	s.mu.Lock()
	s.ensureLoadedLocked()
	entry, ok := s.entries[key]
	if ok && !entry.expires.After(time.Now()) {
		delete(s.entries, key)
		s.markDirtyLocked()
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		return candidates
	}
	for i, cand := range candidates {
		if cand != nil && cand.Auth != nil && accountGateKey(cand) == entry.account {
			if i == 0 {
				return candidates
			}
			ordered := make([]*failoverCandidate, 0, len(candidates))
			ordered = append(ordered, cand)
			ordered = append(ordered, candidates[:i]...)
			ordered = append(ordered, candidates[i+1:]...)
			return ordered
		}
	}
	// Disabled, missing, wrong-realm or otherwise ineligible: the next
	// successful admission will rebind. Never synthesize an auth here.
	return candidates
}

// Bind at slot admission, before the upstream call, so overlapping turns of
// the same session see the same account. A later overflow wins over an older
// in-flight request; its completion cannot flip the binding back.
func (s *sessionBindingStore) begin(key, account string) uint64 {
	if key == "" || account == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	if s.entries == nil {
		s.entries = make(map[string]sessionBinding)
	}
	if len(s.entries) >= maxSessionBindings {
		now := time.Now()
		oldestKey := ""
		var oldest time.Time
		for k, entry := range s.entries {
			if !entry.expires.After(now) {
				delete(s.entries, k)
				continue
			}
			if oldestKey == "" || entry.expires.Before(oldest) {
				oldestKey, oldest = k, entry.expires
			}
		}
		if len(s.entries) >= maxSessionBindings && oldestKey != "" {
			delete(s.entries, oldestKey)
		}
	}
	s.version++
	s.entries[key] = sessionBinding{account: account, version: s.version, expires: time.Now().Add(sessionBindingTTL)}
	s.markDirtyLocked()
	return s.version
}

func (s *sessionBindingStore) finish(key string, version uint64, keep bool) {
	if key == "" || version == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	current, ok := s.entries[key]
	if !ok || current.version != version {
		return
	}
	if !keep {
		delete(s.entries, key)
		s.markDirtyLocked()
		return
	}
	current.expires = time.Now().Add(sessionBindingTTL)
	s.entries[key] = current
	s.markDirtyLocked()
}
