package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestQuotaStatusReadsOnlyPersistedWindows(t *testing.T) {
	now := time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC)
	key := "global:uid-a:deepseek-v4.1-flash"
	state := wbStateFile{FreeModelLimits: map[string]freeModelLimit{
		"global:uid-a:deepseek-v4.1-flash": {FreeUntil: now.Add(time.Hour), PaidUntil: now.Add(2 * time.Hour)},
	}}
	a := wbAccount{AuthIndex: "auth-a", UID: "uid-a", Region: realmGlobal, FreeEligible: true}
	q := freeQuotaFor(a, state, now)
	if q.Status != "exhausted" || q.ResetAt != "2026-10-15T09:00:00Z" || q.PaidUntil != "2026-10-15T10:00:00Z" || q.Fallback {
		t.Fatalf("future quota: %+v", q)
	}
	q = freeQuotaFor(a, state, now.Add(time.Hour))
	if q.Status != "awaiting_verification" || q.PaidStatus != "exhausted" {
		t.Fatalf("expired free quota must await verification, paid stays separate: %+v", q)
	}
	q = freeQuotaFor(a, state, now.Add(3*time.Hour))
	if q.Status != "awaiting_verification" || q.PaidStatus != "awaiting_verification" {
		t.Fatalf("expired paid quota must not expire free quota: %+v", q)
	}
	state.FreeModelLimits[key] = freeModelLimit{FreeUntil: now.Add(time.Hour)}
	q = freeQuotaFor(a, state, now)
	if q.PaidStatus != "unknown" || q.PaidUntil != "" || q.Fallback {
		t.Fatalf("missing paid state inferred: %+v", q)
	}
	state.FreePaidUse = &freePaidUse{Account: "global:uid-a", At: now}
	if !freeQuotaFor(a, state, now).Fallback {
		t.Fatal("missing actual selection evidence")
	}
	if freeQuotaFor(a, state, now.Add(2*time.Minute)).Fallback {
		t.Fatal("stale selection evidence claimed a paid request")
	}
	if freeQuotaFor(wbAccount{UID: "uid-a", Region: realmCN}, state, now) != nil {
		t.Fatal("CN is not part of the free-paid policy")
	}
}

func TestQuotaStatusHandlesMissingStateAndAllAccounts(t *testing.T) {
	now := time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC)
	until := now.Add(time.Hour).Format(time.RFC3339)
	a := wbAccount{UID: "a", Region: realmGlobal, FreeEligible: true}
	b := wbAccount{UID: "b", Region: realmGlobal, FreeEligible: true}
	a.FreeQuota = &freeQuotaStatus{Status: "exhausted", ResetAt: until}
	b.FreeQuota = &freeQuotaStatus{Status: "exhausted", ResetAt: until}
	if got := globalQuotaStatus([]wbAccount{a, b}, true, now); got != "all_exhausted" {
		t.Fatal(got)
	}
	if got := globalQuotaStatus([]wbAccount{a, b}, false, now); got != "exhausted_disabled" {
		t.Fatal(got)
	}
	b.FreeQuota = nil
	if got := globalQuotaStatus([]wbAccount{a, b}, true, now); got != "unknown" {
		t.Fatal(got)
	}
	b.FreeQuota = &freeQuotaStatus{Status: "awaiting_verification", ResetAt: now.Add(-time.Hour).Format(time.RFC3339)}
	if got := globalQuotaStatus([]wbAccount{a, b}, true, now); got != "unknown" {
		t.Fatal(got)
	}
	if got := globalQuotaStatus([]wbAccount{a}, true, now.Add(2*time.Hour)); got != "unknown" {
		t.Fatal(got)
	}
	if got := globalQuotaStatus(nil, true, now); got != "unknown" {
		t.Fatal(got)
	}
}

func Test429ObservationWithoutResetDoesNotAssume24HoursOrEnablePaid(t *testing.T) {
	useTempStateDir(t)
	old := freePaidAuto.Load()
	t.Cleanup(func() { freePaidAuto.Store(old) })
	freePaidAuto.Store(true)
	c := &failoverCandidate{AuthID: "auth-a", Auth: &storedAuth{Account: storedAccount{UID: "uid-a"}, Auth: storedTokens{Domain: "https://www.codebuddy.ai"}}, FreeModel: freeFlashModel, RateModel: freeFlashModel}
	if markFreePaidUnavailable(c, outcomeRateLimited, "ordinary RPM 429", http.StatusTooManyRequests) {
		t.Fatal("ordinary 429 was treated as a confirmed free-window reset")
	}
	state, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	rec := state.FreeModelLimits[freeLimitKey(c)]
	if rec.Free429At.IsZero() || !rec.FreeUntil.IsZero() {
		t.Fatalf("expected observation time only, got %+v", rec)
	}
	if time.Since(rec.Free429At) > time.Minute || rec.Free429At.After(time.Now().Add(time.Second)) {
		t.Fatalf("429 observation time is wrong: %s", rec.Free429At)
	}
	paid := *c
	paid.RateModel, paid.PaidFallback = paidFlashModel, true
	if billingCandidateReady(context.Background(), &paid) || allFreeQuotasExhausted([]*failoverCandidate{c}) {
		t.Fatal("an un-timed 429 was treated as an expired quota and enabled paid fallback")
	}
}

func TestResetDeadlineNeedsSuccessfulRequestBeforeShowingRecovered(t *testing.T) {
	useTempStateDir(t)
	old := freePaidAuto.Load()
	t.Cleanup(func() { freePaidAuto.Store(old) })
	freePaidAuto.Store(true)
	c := &failoverCandidate{AuthID: "auth-a", Auth: &storedAuth{Account: storedAccount{UID: "uid-a"}, Auth: storedTokens{Domain: "https://www.codebuddy.ai"}}, FreeModel: freeFlashModel, RateModel: freeFlashModel}
	reset := time.Now().Add(-time.Minute)
	rememberFreeLimit(c, reset)
	a := wbAccount{AuthIndex: "auth-a", UID: "uid-a", Domain: "https://www.codebuddy.ai", Region: realmGlobal, FreeEligible: true}
	state, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	q := freeQuotaFor(a, state, time.Now())
	if q.Status != "awaiting_verification" || q.Last429At == "" || q.ResetAt == "" {
		t.Fatalf("elapsed reset claimed recovery: %+v", q)
	}
	clearFreeLimit(c) // invoked only by a successful free-account attempt
	state, err = loadState()
	if err != nil {
		t.Fatal(err)
	}
	q = freeQuotaFor(a, state, time.Now())
	if q.Status != "available" || q.Last429At == "" || q.ResetAt == "" {
		t.Fatalf("successful request did not verify restoration: %+v", q)
	}
}

func TestQuotaConfigPersistsThroughHostAndRequiresConfirmation(t *testing.T) {
	old := freePaidAuto.Load()
	t.Cleanup(func() { freePaidAuto.Store(old) })
	freePaidAuto.Store(false)
	applyConfigForTest(t, `{"config":{"free_paid_auto":true}}`)
	if !freePaidAuto.Load() {
		t.Fatal("explicit config opt-in was not applied")
	}
	freePaidAuto.Store(true)
	oldDo := freePaidConfigDo
	t.Cleanup(func() { freePaidConfigDo = oldDo })
	oldFreePaidDo := mmReloadHTTPDo
	t.Cleanup(func() { mmReloadHTTPDo = oldFreePaidDo })
	cases := []struct {
		status        int
		body          string
		good, enabled bool
	}{
		{200, `{"status":"ok"}`, true, true},
		{200, `{}`, false, false},
		{500, `{"config":{"free_paid_auto":true}}`, false, false},
	}
	for _, tc := range cases {
		freePaidConfigDo = func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPatch || req.URL.Path != "/v0/management/plugins/workbuddy/config" || req.Header.Get("Authorization") != "Bearer fake-mgmt" || req.Header.Get("X-Management-Key") != "fake-key" {
				t.Fatalf("host request: %s %s", req.Method, req.URL.Path)
			}
			b, _ := io.ReadAll(req.Body)
			want := `{"config":{"free_paid_auto":false}}`
			if tc.enabled {
				want = `{"config":{"free_paid_auto":true}}`
			}
			if string(b) != want {
				t.Fatal(string(b))
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		}
		starting := !tc.enabled
		freePaidAuto.Store(starting)
		got, status := handleFreePaidConfig(pluginapi.ManagementRequest{Headers: http.Header{"Authorization": {"Bearer fake-mgmt"}, "X-Management-Key": {"fake-key"}}, Body: []byte(mustJSON(map[string]bool{"enabled": tc.enabled}))})
		wantLive := starting
		if tc.good {
			wantLive = tc.enabled
		}
		if (status == 200) != tc.good || (got["persisted"] == true) != tc.good || freePaidAuto.Load() != wantLive {
			t.Fatalf("response %#v %d: %v", got, status, tc)
		}
	}
	freePaidConfigDo = func(*http.Request) (*http.Response, error) {
		t.Fatal("missing credentials reached host")
		return nil, nil
	}
	if _, status := handleFreePaidConfig(pluginapi.ManagementRequest{Body: []byte(`{"enabled":true}`)}); status != 401 {
		t.Fatal(status)
	}
	if _, status := handleFreePaidConfig(pluginapi.ManagementRequest{Body: []byte(`{}`)}); status != 400 {
		t.Fatal(status)
	}
}

func TestManagementRegistrationAdvertisesForkManagementRoutes(t *testing.T) {
	registered := map[string]bool{}
	for _, route := range managementRegistration().Routes {
		registered[route.Method+" "+route.Path] = true
	}
	for _, route := range []string{
		"POST /plugins/workbuddy/free-paid/config",
		"GET /plugins/workbuddy/models/exclusions",
		"POST /plugins/workbuddy/models/exclusions",
	} {
		if !registered[route] {
			t.Fatalf("management registration omits %s", route)
		}
	}
}

func TestManagementHandleRejectsUnknownForkRouteWithJSON(t *testing.T) {
	raw, err := handleManagement(mustJSON(pluginapi.ManagementRequest{
		Method: http.MethodGet,
		Path:   loadedManagementBasePath() + "/plugins/workbuddy/free-paid/config",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || raw[0] != '{' {
		t.Fatalf("unknown route did not return a JSON envelope: %q", raw)
	}
}

func applyConfigForTest(t *testing.T, raw string) {
	t.Helper()
	// Configure normally probes local management endpoints. Avoid any network
	// I/O in these configuration-only tests.
	t.Setenv("USAGE_REPORT_URL", defaultUsageReportURL)
	t.Setenv("WORKBUDDY_DATA_DIR", t.TempDir())
	oldOAuth, oldProbe := oauthRegionValue(), probeUsageReportURLFn
	t.Cleanup(func() {
		_, _ = setOAuthRegionRuntime(oldOAuth)
		probeUsageReportURLFn = oldProbe
	})
	probeUsageReportURLFn = func() string { return defaultUsageReportURL }
	configure([]byte(raw))
}

func TestFreePaidConfigDefaultOffAndExplicitOptIn(t *testing.T) {
	old := freePaidAuto.Load()
	t.Cleanup(func() { freePaidAuto.Store(old) })
	t.Cleanup(func() { probeUsageReportURLFn = probeUsageReportURL })
	oldDo := mmReloadHTTPDo
	t.Cleanup(func() { mmReloadHTTPDo = oldDo })
	mmReloadHTTPDo = func(*http.Request) (*http.Response, error) { t.Fatal("config parse made a request"); return nil, nil }
	applyConfigForTest(t, `{"config":{"free_paid_auto":true}}`)
	if !freePaidAuto.Load() {
		t.Fatal("config map opt-in failed")
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{}`, false}, {`{"config":{}}`, false}, {`{"config":{"free_paid_auto":false}}`, false},
		{`{"config":{"free_paid_auto":true}}`, true}, {`{"config_yaml":"free_paid_auto: true"}`, true},
		{`{"config_yaml":"free_paid_auto: false"}`, false},
	} {
		freePaidAuto.Store(!tc.want)
		applyConfigForTest(t, tc.raw)
		if freePaidAuto.Load() != tc.want {
			t.Fatalf("%s: got %v", tc.raw, freePaidAuto.Load())
		}
	}
	applyConfigForTest(t, ``)
	if freePaidAuto.Load() {
		t.Fatal("missing config enabled paid fallback")
	}
}

func TestQuotaConfigReadEndpointDoesNotWriteOrFetch(t *testing.T) {
	useTempStateDir(t)
	raw := mustJSON(map[string]any{"realm": map[string]any{}, "free_model_limits": map[string]any{"global:uid-a:deepseek-v4.1-flash": map[string]any{"free_until": "2026-10-15T09:00:00Z"}}})
	if err := atomicWriteFile(wbStatePath(), []byte(raw)); err != nil {
		t.Fatal(err)
	}
	oldDo := freePaidConfigDo
	t.Cleanup(func() { freePaidConfigDo = oldDo })
	freePaidConfigDo = func(*http.Request) (*http.Response, error) { t.Fatal("status read contacted host"); return nil, nil }
	a := wbAccount{AuthIndex: "auth-a", UID: "uid-a", Region: realmGlobal, FreeEligible: true, Domain: "https://www.codebuddy.ai"}
	st, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	q := freeQuotaFor(a, st, time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC))
	before, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if q.ResetAt != "2026-10-15T09:00:00Z" || string(before) == "" {
		t.Fatal(q)
	}
}

func TestQuotaSelectionWritesEvidenceOnlyWhenPaidSelected(t *testing.T) {
	useTempStateDir(t)
	old := freePaidAuto.Load()
	t.Cleanup(func() { freePaidAuto.Store(old) })
	freePaidAuto.Store(true)
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[]}`)
	c := &failoverCandidate{AuthID: "a", Auth: &storedAuth{Account: storedAccount{UID: "u"}, Auth: storedTokens{Domain: "https://www.codebuddy.ai"}}, FreeModel: freeFlashModel, RateModel: paidFlashModel, PaidFallback: true}
	if got := billingAttemptBody(body, c); !strings.Contains(string(got), `"model":"deepseek-v4.1-flash-sg"`) {
		t.Fatal(string(got))
	}
	st, err := loadState()
	if err != nil || st.FreePaidUse == nil || st.FreePaidUse.Account != "global:u" {
		t.Fatalf("selection evidence: %+v %v", st.FreePaidUse, err)
	}
	c.PaidFallback = false
	c.RateModel = freeFlashModel
	if got := billingAttemptBody(body, c); string(got) != string(body) {
		t.Fatal(string(got))
	}
	st2, err := loadState()
	if err != nil || st2.FreePaidUse == nil || !st2.FreePaidUse.At.Equal(st.FreePaidUse.At) {
		t.Fatal("free request altered last paid selection")
	}
	state, _ := loadState()
	state.FreePaidUse = &freePaidUse{Account: "global:u", At: time.Now()}
	a := wbAccount{Region: realmGlobal, UID: "u", FreeEligible: true}
	if !freeQuotaFor(a, state, time.Now()).Fallback {
		t.Fatal("persisted paid selection was lost")
	}
}
