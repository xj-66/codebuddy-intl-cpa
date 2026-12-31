package main

// A free model and its credit-billed counterpart are different upstream IDs.
// This policy is intentionally limited to the verified Global DeepSeek pair.
// It is NOT a generic retry-on-429 rule: spending credits requires a live
// vendor opt-in and an explicit free-window refusal with a future reset time.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const freeFlashModel = "deepseek-v4.1-flash"
const paidFlashModel = "deepseek-v4.1-flash-sg"

var freePaidAuto = func() *atomic.Bool {
	v := &atomic.Bool{}
	v.Store(false)
	return v
}()

// Settings are read from CPA's existing plugin config map. Keep the routing
// implementation unaware of how the host persists or renders that map.
func applyFreePaidConfig(cfg map[string]any) {
	freePaidAuto.Store(configBool(cfg, "free_paid_auto", false))
}

func configBool(cfg map[string]any, key string, fallback bool) bool {
	if cfg == nil {
		return fallback
	}
	raw, ok := cfg[key]
	if !ok {
		return fallback
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	}
	return fallback
}

type freeModelLimit struct {
	FreeUntil      time.Time `json:"free_until"`
	PaidUntil      time.Time `json:"paid_until,omitempty"`
	Free429At      time.Time `json:"free_429_at,omitempty"`
	Paid429At      time.Time `json:"paid_429_at,omitempty"`
	FreeVerifiedAt time.Time `json:"free_verified_at,omitempty"`
	PaidVerifiedAt time.Time `json:"paid_verified_at,omitempty"`
}

func cloneFreeModelLimits(in map[string]freeModelLimit) map[string]freeModelLimit {
	if in == nil {
		return nil
	}
	out := make(map[string]freeModelLimit, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func freeLimitKey(c *failoverCandidate) string {
	return accountGateKey(c) + ":" + c.FreeModel
}

// keepPaidAliasesOnFreeRetries prevents an ordinary free-route retry from
// inheriting the paid model used by an earlier request for the same account.
func keepPaidAliasesOnFreeRetries(cands []*failoverCandidate) {
	paid := map[string]bool{}
	for _, c := range cands {
		if c != nil && c.PaidFallback && c.Auth != nil {
			paid[accountGateKey(c)] = true
		}
	}
	for _, c := range cands {
		if c == nil || c.FreeModel != "" || c.Auth == nil || !paid[accountGateKey(c)] {
			continue
		}
		c.FreeModel, c.RateModel, c.PaidFallback = freeFlashModel, freeFlashModel, false
	}
}

func freeLimitFor(c *failoverCandidate) (freeModelLimit, error) {
	st, err := loadState()
	return st.FreeModelLimits[freeLimitKey(c)], err
}

func rememberFreeLimit(c *failoverCandidate, until time.Time) {
	err := mutateState(func(st *wbStateFile) error {
		if st.FreeModelLimits == nil {
			st.FreeModelLimits = map[string]freeModelLimit{}
		}
		rec := st.FreeModelLimits[freeLimitKey(c)]
		now := time.Now().UTC()
		if c.PaidFallback {
			if until.After(rec.PaidUntil) {
				rec.PaidUntil = until
			}
			rec.Paid429At = now
			rec.PaidVerifiedAt = time.Time{}
			st.FreePaidUse = &freePaidUse{Account: accountGateKey(c), At: time.Now().UTC()}
		} else {
			if until.After(rec.FreeUntil) {
				rec.FreeUntil = until
			}
			rec.Free429At = now
			rec.FreeVerifiedAt = time.Time{}
		}
		st.FreeModelLimits[freeLimitKey(c)] = rec
		return nil
	})
	if err != nil {
		guardLogf("free-paid: cannot persist reset for auth=%s: %v", traceSafeID(c.AuthID), err)
	}
}

func clearFreeLimit(c *failoverCandidate) {
	if c.FreeModel == "" {
		return
	}
	_, err := freeLimitFor(c)
	if err != nil {
		return
	}
	_ = mutateState(func(st *wbStateFile) error {
		key := freeLimitKey(c)
		current := st.FreeModelLimits[key]
		now := time.Now().UTC()
		if c.PaidFallback {
			if current.Paid429At.IsZero() || current.PaidUntil.After(now) {
				return nil
			}
			current.PaidVerifiedAt = now
			st.FreeModelLimits[key] = current
			return nil
		}
		if current.Free429At.IsZero() || current.FreeUntil.After(now) {
			return nil
		}
		current.FreeVerifiedAt = now
		st.FreeModelLimits[key] = current
		return nil
	})
}

// Build from enabled physical accounts, before model cooldown filtering, so
// an account's free-window cooldown cannot hide its available paid counterpart.
func buildFreePaidPool(routedID string, storage []byte) (*failoverPool, []byte, error) {
	if !freePaidAuto.Load() {
		return nil, nil, fmt.Errorf("free-paid fallback is disabled")
	}
	var routed *storedAuth
	if len(storage) > 0 {
		routed, _ = parseStored(storage)
	}
	files, err := loadAuthList()
	var accounts []*failoverCandidate
	matched := false
	complete := err == nil
	if err == nil {
		for _, f := range files {
			isRouted := f.AuthIndex == routedID || f.ID == routedID || f.Name == routedID ||
				listEntryMatchesUID(f, routedID, "workbuddy-"+routedID+".json")
			if isRouted {
				matched = true
			}
			if listAuthEntryDisabled(f) || f.AuthIndex == "" {
				continue
			}
			sa, e := authGetSource(f.AuthIndex)
			if e != nil && isRouted {
				sa = routed
			}
			if sa == nil {
				complete = false
				continue
			}
			if !authInRealm(sa, realmGlobal) {
				continue
			}
			c := &failoverCandidate{AuthID: f.AuthIndex, RecordID: f.ID, Aliases: []string{f.Name}, Auth: sa,
				RateModel: freeFlashModel, FreeModel: freeFlashModel}
			if isRouted {
				accounts = append([]*failoverCandidate{c}, accounts...)
			} else {
				accounts = append(accounts, c)
			}
		}
	}
	if !matched && routedID != "" && authInRealm(routed, realmGlobal) {
		accounts = append([]*failoverCandidate{{AuthID: routedID, RecordID: routedID, Auth: routed,
			RateModel: freeFlashModel, FreeModel: freeFlashModel}}, accounts...)
	}
	// The legacy helper must not guess an expired free window. A restored
	// window remains awaiting verification until a real request confirms it.
	for _, c := range accounts {
		rec, err := freeLimitFor(c)
		if err != nil || rec.FreeUntil.IsZero() || !rec.FreeUntil.After(time.Now()) {
			return nil, nil, fmt.Errorf("unconfirmed free window")
		}
	}
	if len(accounts) == 0 {
		return nil, nil, fmt.Errorf("no enabled Global account for %s", freeFlashModel)
	}
	// Preserve the existing bounded recovery probe for ordinary RPM/429
	// cooldowns, without ever probing a known free-token window early.
	available := false
	var probe *failoverCandidate
	for _, c := range accounts {
		rec, e := freeLimitFor(c)
		if e == nil && rec.FreeUntil.After(time.Now()) {
			continue
		}
		if !candidateOnCooldown(c) {
			available = true
			break
		}
		if candidateSoftCooldown(c) && (probe == nil || candidateProbeAt(c).Before(candidateProbeAt(probe))) {
			probe = c
		}
	}
	if !available && probe != nil {
		probe.RecoveryProbe = true
	}
	pool := &failoverPool{Primary: accounts[0]}
	pool.Others = append(pool.Others, accounts[1:]...)
	if complete {
		for _, c := range accounts {
			paid := *c
			paid.RateModel, paid.PaidFallback = paidFlashModel, true
			paid.RecoveryProbe = false
			pool.Others = append(pool.Others, &paid)
		}
	}
	return pool, storageJSONForAuth(accounts[0].Auth), nil
}

var freePaidRoundRobin atomic.Uint64

func preferFreeCandidates(session string, candidates []*failoverCandidate) []*failoverCandidate {
	var free, paid []*failoverCandidate
	freePaid := false
	for _, c := range candidates {
		if c == nil {
			continue
		}
		freePaid = freePaid || c.FreeModel != ""
		if c.PaidFallback {
			paid = append(paid, c)
		} else {
			free = append(free, c)
		}
	}
	if freePaid {
		keepPaidAliasesOnFreeRetries(free)
		keepPaidAliasesOnFreeRetries(paid)
		filteredPaid := make([]*failoverCandidate, 0, len(paid))
		for _, c := range free {
			if c == nil || c.FreeModel == "" || c.PaidFallback {
				continue
			}
		}
		// A paid attempt's credit cooldown is account-specific, never a
		// reason to discard a different account's recovered free route.
		for _, c := range paid {
			creditCooldown := candidateOnCooldown(c) && candidateCooldownState(c).Reason == "credits_exhausted"
			if creditCooldown && hasAnotherRestoredFreeRoute(c, free) {
				continue
			}
			filteredPaid = append(filteredPaid, c)
		}
		paid = filteredPaid
		turn := freePaidRoundRobin.Add(1) - 1
		free = rotateFreePaidCandidates(free, turn)
		paid = rotateFreePaidCandidates(paid, turn)
	}
	return append(chatSessions.preferred(session, free), chatSessions.preferred(session, paid)...)
}

func rotateFreePaidCandidates(candidates []*failoverCandidate, turn uint64) []*failoverCandidate {
	if len(candidates) < 2 {
		return candidates
	}
	// The host's routed account is not a stable ordering across requests.
	sort.Slice(candidates, func(i, j int) bool { return accountGateKey(candidates[i]) < accountGateKey(candidates[j]) })
	start := int(turn % uint64(len(candidates)))
	return append(append(make([]*failoverCandidate, 0, len(candidates)), candidates[start:]...), candidates[:start]...)
}

func hasPendingFreeCandidate(before, all []*failoverCandidate) bool {
	free := make(map[string]bool)
	for _, c := range all {
		if c != nil && c.FreeModel != "" && !c.PaidFallback {
			free[freeLimitKey(c)] = true
		}
	}
	for _, c := range before {
		if c != nil && c.FreeModel != "" && !c.PaidFallback {
			delete(free, freeLimitKey(c))
		}
	}
	return len(free) > 0
}

func allFreeQuotasExhausted(candidates []*failoverCandidate) bool {
	if !freePaidAuto.Load() {
		return false
	}
	state, err := loadState()
	if err != nil {
		return false
	}
	now := time.Now()
	for _, c := range candidates {
		if c == nil || c.FreeModel == "" || c.PaidFallback {
			continue
		}
		key := freeLimitKey(c)
		until := state.FreeModelLimits[key].FreeUntil
		if until.IsZero() || !until.After(now) {
			return false
		}
	}
	return true
}

func billingCandidateReady(ctx context.Context, c *failoverCandidate) bool {
	// Check before paidSwitchAllowed performs its catalog GET, not just before
	// sending the eventual billed chat request.
	if checkModelExclusion(c.RateModel, nil) != nil {
		return false
	}
	if c.FreeModel == "" {
		return true
	}
	rec, err := freeLimitFor(c)
	if !c.PaidFallback {
		return err != nil || !rec.FreeUntil.After(time.Now())
	}
	if !freePaidAuto.Load() || err != nil || !rec.FreeUntil.After(time.Now()) || rec.PaidUntil.After(time.Now()) {
		return false
	}
	for _, id := range effectiveSettings(realmGlobal).Disabled {
		if id == c.RateModel {
			return false
		}
	}
	if !paidSwitchAllowed(ctx, c) {
		return false
	}
	// A slow config fetch must not send a paid request after free service resumed.
	rec, err = freeLimitFor(c)
	return err == nil && rec.FreeUntil.After(time.Now()) && !rec.PaidUntil.After(time.Now())
}

func billingAttemptBody(body []byte, c *failoverCandidate) []byte {
	if c.FreeModel != "" {
		if c.PaidFallback {
			guardLogf("free-paid: auth=%s using=%s", traceSafeID(c.AuthID), c.RateModel)
			rememberFreePaidSelection(c)
		}
		return rewriteModelInBody(body, c.RateModel)
	}
	return body
}

// Called at the actual paid rewrite, not when constructing a candidate pool.
// A refusal to use credits must not be reported as a paid request in flight.
func rememberFreePaidSelection(c *failoverCandidate) {
	_ = mutateState(func(st *wbStateFile) error {
		if !freePaidAuto.Load() {
			return nil
		}
		st.FreePaidUse = &freePaidUse{Account: accountGateKey(c), At: time.Now().UTC()}
		return nil
	})
}

func executedCandidateModel(c *failoverCandidate, fallback string) string {
	if c.FreeModel != "" {
		return c.RateModel
	}
	return fallback
}

// Localized vendor reset timestamps. An unzoned timestamp is Beijing time,
// as in WorkBuddy's Chinese UI; explicit UTC/GMT offsets take precedence.
var freeResetRE = regexp.MustCompile(`(?i)(?:reset\s+at|将在|将于|恢复时间[：:]?|重置时间[：:]?)\s*[" ]*(\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2})\s*(Z|(?:UTC|GMT)\s*[+-]\d{1,2}(?::\d{2})?|[+-]\d{2}:\d{2})?`)

func freeQuotaResetAt(body string) time.Time {
	m := freeResetRE.FindStringSubmatch(body)
	if len(m) < 2 {
		return time.Time{}
	}
	zone := strings.ToUpper(strings.ReplaceAll(m[2], " ", ""))
	offset := 8 * 3600
	if zone == "Z" {
		offset = 0
	} else if zone != "" {
		zone = strings.TrimPrefix(strings.TrimPrefix(zone, "UTC"), "GMT")
		sign := 1
		if strings.HasPrefix(zone, "-") {
			sign = -1
		}
		parts := strings.Split(strings.TrimLeft(zone, "+-"), ":")
		h, e := strconv.Atoi(parts[0])
		if e != nil || h > 14 {
			return time.Time{}
		}
		minute := 0
		if len(parts) == 2 {
			minute, e = strconv.Atoi(parts[1])
			if e != nil || minute > 59 {
				return time.Time{}
			}
		}
		if h == 14 && minute != 0 {
			return time.Time{}
		}
		offset = sign * (h*3600 + minute*60)
	}
	t, _ := time.ParseInLocation("2006-01-02 15:04:05", strings.ReplaceAll(m[1], "T", " "), time.FixedZone("vendor", offset))
	return t
}

func confirmedFreeLimit(status int, body string) time.Time {
	if status < 400 || status >= 500 || status == http.StatusPaymentRequired ||
		(status != http.StatusTooManyRequests && upstreamErrorCode(body) != "6004") ||
		upstreamErrorCode(body) == "14018" || strings.Contains(strings.ToLower(body), "credits exhausted") || strings.Contains(strings.ToLower(body), "insufficient credit") {
		return time.Time{}
	}
	lower := strings.ToLower(body)
	quota := false
	for _, text := range []string{"usage exceeds frequency limit", "your usage will reset at", "free quota", "free service", "free usage", "恢复免费", "免费额度", "使用量已超出频率限制", "达到频控限制"} {
		if strings.Contains(lower, text) {
			quota = true
			break
		}
	}
	if !quota {
		return time.Time{}
	}
	until := freeQuotaResetAt(body)
	if !until.After(time.Now()) {
		return time.Time{}
	}
	return until
}

// A precise free reset is not capped to the normal 10-minute soft cooldown.
// Paid quota refusals get their own deadline and cannot erase the free reset.
func markFreePaidUnavailable(c *failoverCandidate, outcome attemptOutcome, body string, status int) bool {
	if c.FreeModel == "" {
		return false
	}
	if outcome == outcomeRateLimited {
		until := confirmedFreeLimit(status, body)
		rememberFreeLimit(c, until)
		if !until.IsZero() {
			guardLogf("free-paid: auth=%s model=%s limited_until=%s", traceSafeID(c.AuthID), c.RateModel, until.UTC().Format(time.RFC3339))
			return true
		}
	}
	if c.PaidFallback && outcome == outcomeAccountExhausted {
		// Empty credits must not disable the free model after its reset.
		for _, id := range candidateCooldownIDs(c) {
			markAuthCooldownReason(modelCooldownKey(id, c.RateModel), time.Now().Add(defaultCooldownDuration), "credits_exhausted")
		}
		return true
	}
	return false
}

type paidSwitchCacheEntry struct {
	mu      sync.Mutex
	Until   time.Time
	Allowed bool
}

var paidSwitchCache sync.Map

func paidSwitchAllowed(ctx context.Context, c *failoverCandidate) bool {
	key := accountGateKey(c)
	v, _ := paidSwitchCache.LoadOrStore(key, &paidSwitchCacheEntry{})
	entry := v.(*paidSwitchCacheEntry)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.Until.After(time.Now()) {
		return entry.Allowed
	}
	entry.Allowed = false
	entry.Until = time.Now().Add(30 * time.Second)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, billingBaseFor(c.Auth)+"/v3/config", nil)
	if err != nil {
		return false
	}
	billingHeaders(req, c.Auth)
	req.Header.Set("User-Agent", "WorkBuddy/5.12.5 workbuddy-ai/5.12.5 CLI/2.181.0")
	resp, err := hostHTTPDo(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return false
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Models []struct {
				ID       string `json:"id"`
				Credits  string `json:"credits"`
				Disabled bool   `json:"disabled"`
			} `json:"models"`
			Features struct {
				Limits struct {
					Lines []struct {
						Free  string `json:"freeId"`
						Paid  string `json:"paidId"`
						Allow bool   `json:"allowPaidSwitch"`
					} `json:"lines"`
				} `json:"ModelRateLimitCap"`
			} `json:"productFeaturesConfig"`
		} `json:"data"`
	}
	if json.Unmarshal(resp.Body, &env) != nil || env.Code != 0 {
		return false
	}
	freeListed, paidListed, allowed := false, false, false
	for _, m := range env.Data.Models {
		if m.Disabled {
			continue
		}
		x, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(m.Credits), "x"), 64)
		if err != nil {
			continue
		}
		if m.ID == freeFlashModel && x == 0 {
			freeListed = true
		}
		if m.ID == paidFlashModel && x > 0 {
			paidListed = true
		}
	}
	for _, line := range env.Data.Features.Limits.Lines {
		if line.Free == freeFlashModel && line.Paid == paidFlashModel && line.Allow {
			allowed = true
		}
	}
	entry.Allowed = freeListed && paidListed && allowed
	entry.Until = time.Now().Add(5 * time.Minute)
	return entry.Allowed
}

func classifyBillingFailure(c *failoverCandidate, status int, body string) attemptOutcome {
	if c.FreeModel != "" && !confirmedFreeLimit(status, body).IsZero() {
		return outcomeRateLimited
	}
	return classifyAccountFailure(status, body)
}

// hasAnotherRestoredFreeRoute keeps a credit-only cooldown on one paid
// attempt from suppressing a different account's recovered free route.
func hasAnotherRestoredFreeRoute(c *failoverCandidate, candidates []*failoverCandidate) bool {
	for _, peer := range candidates {
		if peer == nil || peer.FreeModel == "" || peer.PaidFallback || candidateOnCooldown(peer) {
			continue
		}
		if c != nil && c.Auth != nil && peer.Auth != nil && accountGateKey(c) == accountGateKey(peer) {
			continue
		}
		limit, err := freeLimitFor(peer)
		if err == nil && !limit.FreeUntil.After(time.Now()) {
			return true
		}
	}
	return false
}
