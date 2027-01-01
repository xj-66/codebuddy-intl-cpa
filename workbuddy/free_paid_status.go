package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type freeQuotaStatus struct {
	AccountKey string `json:"-"`
	Status     string `json:"status"` // unknown | exhausted | awaiting_verification | available
	ResetAt    string `json:"reset_at,omitempty"`
	Last429At  string `json:"last_429_at,omitempty"`
	PaidUntil  string `json:"paid_reset_at,omitempty"`
	PaidStatus string `json:"paid_status"` // independent of the free window
	Paid429At  string `json:"paid_last_429_at,omitempty"`
	Fallback   bool   `json:"paid_fallback"`
	Global     string `json:"global_status"`
}

type freePaidUse struct {
	Account string    `json:"account"`
	At      time.Time `json:"at"`
}

func quotaWindow(until, now time.Time) (string, string) {
	if until.IsZero() {
		return "unknown", ""
	}
	utc := until.UTC()
	if utc.After(now) {
		return "exhausted", utc.Format(time.RFC3339Nano)
	}
	return "awaiting_verification", utc.Format(time.RFC3339Nano)
}

func freeQuotaFor(a wbAccount, state wbStateFile, now time.Time) *freeQuotaStatus {
	if a.Region != realmGlobal {
		return nil
	}
	q := &freeQuotaStatus{Status: "unknown", PaidStatus: "unknown", Global: "unknown"}
	domain := a.Domain
	if domain == "" {
		domain = "https://www.codebuddy.ai"
	}
	auth := &storedAuth{Account: storedAccount{UID: a.UID}, Auth: storedTokens{Domain: domain}}
	key := accountGateKey(&failoverCandidate{AuthID: a.AuthIndex, Auth: auth})
	if a.UID == "" {
		key = a.AuthIndex
	}
	q.AccountKey = key
	rec, found := state.FreeModelLimits[key+":"+freeFlashModel]
	if found {
		q.Status, q.ResetAt = quotaWindow(rec.FreeUntil, now)
		q.PaidStatus, q.PaidUntil = quotaWindow(rec.PaidUntil, now)
		if !rec.Free429At.IsZero() && rec.FreeVerifiedAt.After(rec.Free429At) && (rec.FreeUntil.IsZero() || !rec.FreeUntil.After(now)) {
			q.Status = "available"
		}
		if !rec.Paid429At.IsZero() && rec.PaidVerifiedAt.After(rec.Paid429At) && (rec.PaidUntil.IsZero() || !rec.PaidUntil.After(now)) {
			q.PaidStatus = "available"
		}
		if !rec.Free429At.IsZero() {
			q.Last429At = rec.Free429At.UTC().Format(time.RFC3339Nano)
		}
		if !rec.Paid429At.IsZero() {
			q.Paid429At = rec.Paid429At.UTC().Format(time.RFC3339Nano)
		}
	}
	// Only routing's recorded paid selection can claim a recent paid request.
	// A reset timestamp or enabled switch is not evidence of a selected model.
	q.Fallback = a.PaidFallbackActive || (state.FreePaidUse != nil && state.FreePaidUse.Account == key && !state.FreePaidUse.At.IsZero() && now.Sub(state.FreePaidUse.At) >= 0 && now.Sub(state.FreePaidUse.At) < time.Minute)
	if !a.FreeEligible {
		q.Status, q.ResetAt = "unknown", ""
	}
	return q
}

func globalQuotaStatus(accounts []wbAccount, enabled bool, now time.Time) string {
	eligible, unknown := 0, 0
	for _, a := range accounts {
		if a.Region != realmGlobal || a.Disabled || !a.FreeEligible {
			continue
		}
		eligible++
		q := a.FreeQuota
		if q == nil || q.Status == "unknown" {
			unknown++
			continue
		}
		// A zero timestamp and an elapsed timestamp are both awaiting a real
		// request; neither proves the free quota has been restored.
		if q.ResetAt == "" {
			unknown++
			continue
		}
		until, err := time.Parse(time.RFC3339Nano, q.ResetAt)
		if err != nil || !until.After(now) {
			return "unknown"
		}
	}
	if eligible == 0 {
		return "unknown"
	}
	if unknown > 0 {
		return "unknown"
	}
	if !enabled {
		return "exhausted_disabled"
	}
	return "all_exhausted"
}

// Patch only the plugin's own config through CPA. Forward the current request
// credential to the host; never persist or log it, and never echo a management
// response that might include unrelated config fields.
func handleFreePaidConfig(req pluginapi.ManagementRequest) (map[string]any, int) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || body.Enabled == nil {
		return map[string]any{"error": "enabled must be true or false"}, http.StatusBadRequest
	}
	authz := strings.TrimSpace(req.Headers.Get("Authorization"))
	mgmtKey := strings.TrimSpace(req.Headers.Get("X-Management-Key"))
	if authz == "" && mgmtKey == "" {
		return map[string]any{"error": "host management credentials are required to save this setting"}, http.StatusUnauthorized
	}
	payload, _ := json.Marshal(map[string]any{"config": map[string]any{"free_paid_auto": *body.Enabled}})
	target := strings.TrimRight(selfURLValue(), "/") + "/v0/management/plugins/" + pluginRouteID + "/config"
	upstream, err := http.NewRequest(http.MethodPatch, target, bytes.NewReader(payload))
	if err != nil {
		return map[string]any{"error": "invalid host configuration endpoint"}, http.StatusBadGateway
	}
	upstream.Header.Set("Content-Type", "application/json")
	if authz != "" {
		upstream.Header.Set("Authorization", authz)
	}
	if mgmtKey != "" {
		upstream.Header.Set("X-Management-Key", mgmtKey)
	}
	resp, err := freePaidConfigDo(upstream)
	if err != nil {
		return map[string]any{"error": "could not save host plugin configuration"}, http.StatusBadGateway
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || err != nil {
		return map[string]any{"error": "host did not save plugin configuration"}, http.StatusBadGateway
	}
	// CPA PATCH /config acknowledges persistence with {"status":"ok"} rather
	// than echoing the full config. Accept that acknowledgement only after a
	// successful 2xx save; never infer success from a transport error or 4xx.
	var ack struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil || ack.Status != "ok" {
		return map[string]any{"error": "host did not confirm the saved setting"}, http.StatusBadGateway
	}
	// Adopt the acknowledged value locally before returning. CPA's config reload
	// callback is asynchronous, so an immediate dashboard refresh could otherwise
	// report the previous value and uncheck the panel toggle after a successful
	// save. The later host reload applies the same persisted value again.
	applyFreePaidConfig(map[string]any{"free_paid_auto": *body.Enabled})
	return map[string]any{"enabled": *body.Enabled, "persisted": true}, http.StatusOK
}

var freePaidConfigDo = func(req *http.Request) (*http.Response, error) {
	return mmReloadHTTPDo(req)
}
