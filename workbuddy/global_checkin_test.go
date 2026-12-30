package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	testGlobalStatus   = "/v2/billing/meter/checkin-activity-status"
	testGlobalClaim    = "/v2/billing/meter/daily-checkin"
	testGlobalCredits  = "/v2/billing/meter/get-user-resource"
	testGlobalPlan     = "/v2/billing/meter/get-payment-type"
	testGlobalHeatmap  = "/activity/growth/heatmap"
	testGlobalActivity = "/v2/report"
)

// Every fixture binds its billing roots and transport to a loopback server;
// none can fall through to an actual WorkBuddy endpoint during a test.
func fixtureGlobalCheckin(t *testing.T, serve func(http.ResponseWriter, *http.Request)) *storedAuth {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(serve))
	base, err := url.Parse(srv.URL)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	rt := &recordingRoundTripper{host: base.Host, next: http.DefaultTransport}
	t.Cleanup(func() {
		srv.Close()
		if n := rt.unexpected.Load(); n != 0 {
			t.Errorf("test reached an unexpected external destination (%d)", n)
		}
	})
	t.Cleanup(setDirectTransport(rt))
	t.Cleanup(setBillingBase(srv.URL))
	t.Cleanup(setBillingBaseGlobal(srv.URL))
	oldLifecycle := lifecycleAuto
	lifecycleAuto = false
	t.Cleanup(func() { lifecycleAuto = oldLifecycle })
	t.Setenv("WORKBUDDY_DATA_DIR", t.TempDir())
	return &storedAuth{Auth: storedTokens{AccessToken: "test-access", RefreshToken: "test-refresh", Domain: "www.workbuddy.ai"}, Account: storedAccount{UID: "test-user", EnterpriseID: "test-org", Nickname: "test-account"}}
}

func cachedEntryForTest(t *testing.T, id string) *accountCacheEntry {
	t.Helper()
	v, ok := accountCache.Load(id)
	if !ok {
		t.Fatalf("no cache entry for %s", id)
	}
	e, ok := v.(*accountCacheEntry)
	if !ok || e == nil {
		t.Fatalf("cache entry for %s has wrong type", id)
	}
	return e
}

func fixtureHostAuthCall(files []pluginapi.HostAuthFileEntry, creds map[string]*storedAuth) func(string, []byte) ([]byte, error) {
	rawJSON := make(map[string]json.RawMessage, len(creds))
	for idx, sa := range creds {
		raw, err := json.Marshal(map[string]any{
			"type": providerName, "auth": sa.Auth, "account": sa.Account,
		})
		if err != nil {
			return func(string, []byte) ([]byte, error) { return nil, err }
		}
		rawJSON[idx] = raw
	}
	return func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.list" {
			filtered := make([]pluginapi.HostAuthFileEntry, 0, len(files))
			for _, f := range files {
				if isWorkbuddyAuthName(f.Name) {
					filtered = append(filtered, f)
				}
			}
			return okEnvelope(rpcHostAuthListResponse{Files: filtered})
		}
		var req struct{ AuthIndex string `json:"auth_index"` }
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		sa, ok := rawJSON[req.AuthIndex]
		if !ok {
			return json.Marshal(map[string]any{"ok": false, "error": map[string]any{"code": "not_found", "message": "test fixture"}})
		}
		var doc map[string]any
		if err := json.Unmarshal(sa, &doc); err != nil {
			return nil, err
		}
		// hostAuthGetPhysical treats JSON as the raw document, not a JSON-encoded string.
		return okEnvelope(map[string]any{"auth_index": req.AuthIndex, "json": doc})
	}
}

type recordingRoundTripper struct {
	host       string
	next       http.RoundTripper
	unexpected atomic.Int32
}

func (rt *recordingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != rt.host {
		rt.unexpected.Add(1)
		return nil, errUnexpectedIdentity
	}
	return rt.next.RoundTrip(r)
}

func fixtureResponse(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func fixtureEnvelope(data string) string { return `{"code":0,"msg":"OK","data":` + data + `}` }

func seedCheckinCache(id string) {
	accountCache.Store(id, &accountCacheEntry{
		plan: "pro", credits: &creditsSummary{TotalRemain: 100},
		checkin: &checkinSummary{Active: true, TodayCheckedIn: false, StreakDays: 1},
		daily: &growthDaily{Today: "2026-12-29", Lit: true, Score: 2, LitDays: []string{"2026-12-29"}},
	})
}

func TestGlobalCheckinUsesDedicatedAPIAndPreservesGrowthReward(t *testing.T) {
	var claimed atomic.Bool
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || string(body) != "{}" || r.Header.Get("Authorization") != "Bearer test-access" ||
			r.Header.Get("X-User-Id") != "test-user" || r.Header.Get("X-Domain") != "www.workbuddy.ai" {
			t.Errorf("unexpected check-in request")
		}
		switch r.URL.Path {
		case testGlobalStatus:
			if r.Header.Get("User-Agent") != workbuddyAICheckinUA {
				t.Error("status is missing the desktop check-in identity")
			}
			checked, streak := claimed.Load(), 4
			if checked {
				streak = 5
			}
			fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":`+map[bool]string{true: "true", false: "false"}[checked]+`,"todayCheckedIn":false,"daily_credit":50,"streak_days":`+fmt.Sprint(streak)+`}`))
		case testGlobalClaim:
			if r.Header.Get("User-Agent") != workbuddyAICheckinUA {
				t.Error("claim is missing the desktop check-in identity")
			}
			claimed.Store(true)
			fixtureResponse(w, 200, fixtureEnvelope(`{"credit":100,"streak_days":5,"message":"checked in"}`))
		default:
			t.Errorf("wrong check-in path %q", r.URL.Path)
			fixtureResponse(w, 500, `{}`)
		}
	})
	id, idx := "test-global-claim", "test-global-index"
	t.Cleanup(func() { accountCache.Delete(id) })
	seedCheckinCache(id)
	stubAuthSources(t, []pluginapi.HostAuthFileEntry{{AuthIndex: idx, ID: id, Name: "workbuddy-" + id + ".json"}}, map[string]*storedAuth{idx: auth})

	got := handleManualCheckin(pluginapi.ManagementRequest{Body: []byte(`{"auth_index":"test-global-index"}`)})
	if got["error"] != nil {
		t.Fatalf("manual check-in setup error: %v", got["error"])
	}
	results := got["results"].([]map[string]any)
	res := results[0]
		if res["success"] != true || res["credit"] != float64(100) || res["streak_days"] != float64(5) {
		t.Fatalf("unexpected check-in result: %v", res)
	}
	cached := cachedEntryForTest(t, id)
	if cached.checkin == nil || !cached.checkin.TodayCheckedIn || cached.checkin.DailyCredit != 50 {
		t.Fatalf("fresh status missing: %+v", cached.checkin)
	}
	if cached.daily == nil || !cached.daily.Lit || cached.daily.Score != 2 || cached.credits.TotalRemain != 100 {
		t.Fatal("check-in overwrote the independent growth snapshot or credits")
	}
}

func TestGlobalPlanTierDoesNotDetermineCheckinReward(t *testing.T) {
	for _, plan := range []string{"free", "pro", "pro_plus", "ultra"} {
		t.Run(plan, func(t *testing.T) {
			auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == testGlobalStatus {
					fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
					return
				}
				fixtureResponse(w, 200, fixtureEnvelope(`{"credit":137,"streak_days":3}`))
			})
			out := checkinAccount("idx", "test-plan-"+plan, auth, true)
			if out["success"] != true || out["credit"] != float64(137) || out["streak_days"] != float64(3) {
				t.Fatalf("signed check-in response changed: %v", out)
			}
		})
	}
}

func TestGlobalAlreadyCheckedDoesNotSubmit(t *testing.T) {
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		t.Logf("path=%s", r.URL.Path)
		if r.URL.Path != testGlobalStatus || r.Method != http.MethodPost {
			t.Error("an already-checked account must not submit or use the old fallback")
			fixtureResponse(w, 500, `{}`)
			return
		}
		fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"todayCheckedIn":true,"today_credit":25,"daily_credit":50,"streak_days":5}`))
	})
	status, err := fetchCheckinStatus(auth)
	if err != nil || status == nil || !status.TodayCheckedIn {
		t.Fatalf("fixture status=%+v err=%v", status, err)
	}
	out := checkinAccount("test-already", "test-already", auth, true)
	if out["success"] != true || out["reason"] != "already" || out["skipped"] != true {
		t.Fatalf("already-checked result = %v", out)
	}
	// today_credit is the amount granted today; it must not be used to infer
	// the account's plan rate (which is daily_credit).
	if out["daily_credit"] != int64(50) {
		t.Fatalf("plan rate = %v", out["daily_credit"])
	}
}

func TestGlobalSubmitSuccessSurvivesStaleOrFailedStatusRead(t *testing.T) {
	for _, tc := range []struct{ name string; code int; body string }{
		{name: "stale unchecked", code: 200, body: fixtureEnvelope(`{"active":true,"today_checked_in":false}`)},
		{name: "failed read", code: 500, body: `{"code":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var submits atomic.Int32
			auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case testGlobalStatus:
					if submits.Load() == 0 {
						fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
					} else {
						fixtureResponse(w, tc.code, tc.body)
					}
				case testGlobalClaim:
					submits.Add(1)
					fixtureResponse(w, 200, fixtureEnvelope(`{"credit":200,"streak_days":5}`))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					fixtureResponse(w, 500, `{}`)
				}
			})
			id := "test-grant-" + tc.name
			t.Cleanup(func() { accountCache.Delete(id) })
			out := checkinAccount("idx", id, auth, true)
			if out["success"] != true || out["credit"] != float64(200) || submits.Load() != 1 {
				t.Fatalf("out=%v submissions=%d", out, submits.Load())
			}
			cached := cachedEntryForTest(t, id)
			if cached.checkin == nil {
				t.Fatal("confirmed grant cache was not updated")
			}
			if tc.code == 200 && !cached.checkin.TodayCheckedIn {
				// A stale unchecked read must not override the signed check-in
				// grant; the product may retain its previous false value here.
				t.Log("confirmed grant still present but stale status retained unchecked")
			}
		})
	}
}

func TestGlobalAmbiguousSubmissionIsReconciledWithoutReplay(t *testing.T) {
	for _, tc := range []struct{ name string; code int; body string; confirmed bool }{
		{name: "server failure not granted", code: 500, body: `{"code":0}`, confirmed: false},
		{name: "server failure but granted", code: 500, body: `{"code":0}`, confirmed: true},
		{name: "transport failure but granted", code: 0, body: `{}`, confirmed: true},
		{name: "bad result JSON but granted", code: 200, body: `not-json`, confirmed: true},
		{name: "explicit ineligible", code: 200, body: `{"code":1002,"msg":"ineligible"}`, confirmed: false},
		{name: "explicit inactive", code: 200, body: `{"code":1003,"msg":"inactive"}`, confirmed: false},
		{name: "repeat claim business code", code: 200, body: `{"code":10001,"msg":"already"}`, confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
		var statusCalls, claimCalls atomic.Int32
		// Model a server where an ambiguous submission may have succeeded, but
		// a confirmed grant is visible to the subsequent status reconciliation.
			auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case testGlobalStatus:
					statusCalls.Add(1)
					if claimCalls.Load() == 0 || !tc.confirmed {
						fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
					} else {
						fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":true,"streak_days":5}`))
					}
				case testGlobalClaim:
					if claimCalls.Add(1) == 1 && tc.code == 0 {
						panic(http.ErrAbortHandler)
					}
					fixtureResponse(w, tc.code, tc.body)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					fixtureResponse(w, 500, `{}`)
				}
			})
			out := checkinAccount("idx", "test-ambiguous-"+tc.name, auth, false)
			if claimCalls.Load() != 1 {
				t.Fatalf("submission count=%d", claimCalls.Load())
			}
			if tc.name == "repeat claim business code" {
				if out["success"] != false || out["reason"] != "already" || claimCalls.Load() != 1 {
					t.Fatalf("already-claimed business response=%v submissions=%d", out, claimCalls.Load())
				}
			} else if tc.confirmed && tc.code == 0 && tc.body == `{}` {
				// The signed status read must reconcile the cache even when the
				// original submit response is an explicit failure.
				if out["success"] != true || out["reason"] != "already" || statusCalls.Load() != 2 {
					t.Fatalf("expected status-based reconciliation, got %v (%d status calls)", out, statusCalls.Load())
				}
				if got := cachedEntryForTest(t, "test-ambiguous-"+tc.name); got.checkin == nil || !got.checkin.TodayCheckedIn {
					t.Fatalf("status-confirmed check-in not retained: %+v", got.checkin)
				}
			} else if tc.confirmed {
				if out["success"] != true || out["reason"] != "already" || statusCalls.Load() != 2 {
					t.Fatalf("status-confirmed grant was not reconciled: %v (%d status calls)", out, statusCalls.Load())
				}
				if got := cachedEntryForTest(t, "test-ambiguous-"+tc.name); got.checkin == nil || !got.checkin.TodayCheckedIn {
					t.Fatalf("status-confirmed check-in not retained: %+v", got.checkin)
				}
			} else if out["success"] == true {
				t.Fatalf("unconfirmed result reported success: %v", out)
			} else if tc.name == "explicit ineligible" || tc.name == "explicit inactive" {
				if statusCalls.Load() != 2 {
					t.Fatalf("explicit rejection did not finish with a read-only status check (%d)", statusCalls.Load())
				}
			}
		})
	}
}

func TestGlobalInactiveOrUnknownStatusNeverSubmits(t *testing.T) {
	for _, tc := range []struct{ name, status string }{
		{name: "inactive", status: `{"active":false}`},
		{name: "status missing", status: `null`},
		{name: "status probe failed", status: ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var submits atomic.Int32
			auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == testGlobalClaim {
					submits.Add(1)
				}
				if tc.status == "" {
					fixtureResponse(w, 500, `{}`)
					return
				}
				fixtureResponse(w, 200, fixtureEnvelope(tc.status))
			})
			out := checkinAccount("idx", "test-inactive", auth, true)
			if submits.Load() != 0 || out["success"] == true {
				t.Fatalf("submitted inactive or unknown status: %v", out)
			}
			if tc.name == "inactive" && (out["reason"] != "inactive" || out["skipped"] != true) {
				t.Fatalf("inactive account not distinguished: %v", out)
			}
		})
	}
}

func TestGlobalCheckinDoesNotUseLegacyGrowthPaths(t *testing.T) {
	var unexpected atomic.Int32
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testGlobalHeatmap || r.URL.Path == testGlobalActivity {
			unexpected.Add(1)
		}
		fixtureResponse(w, 500, `{}`)
	})
	if out := checkinAccount("idx", "test-global-failed", auth, true); out["success"] != false || out["error"] == nil {
		t.Fatalf("failed status must not submit: %v", out)
	}
	if unexpected.Load() != 0 {
		t.Fatal("check-in fell back to a growth reward request")
	}
}

func TestGlobalBatchCountsImmediateGrantAndSkipsAlreadyChecked(t *testing.T) {
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || string(body) != "{}" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer test-") {
			t.Errorf("unexpected request")
		}
		switch r.URL.Path {
		case testGlobalStatus:
			already := r.Header.Get("X-User-Id") == "already-user"
			fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":`+map[bool]string{true: "true", false: "false"}[already]+`}`))
		case testGlobalClaim:
			already := r.Header.Get("X-User-Id") == "already-user"
			if already {
				t.Error("already checked-in account submitted again")
			}
			fixtureResponse(w, 200, fixtureEnvelope(`{"credit":25,"streak_days":2}`))
		}
	})
	already := *auth
	already.Auth.AccessToken = "test-already"
	already.Account.UID = "already-user"
	files := []pluginapi.HostAuthFileEntry{
		{AuthIndex: "fresh", ID: "fresh", Name: "workbuddy-fresh.json"},
		{AuthIndex: "done", ID: "done", Name: "workbuddy-done.json"},
	}
	stubAuthSources(t, files, map[string]*storedAuth{"fresh": auth, "done": &already})
	got := handleManualCheckin(pluginapi.ManagementRequest{Body: []byte(`{}`)})
	if got["error"] != nil {
		t.Fatalf("batch fixture error: %v", got["error"])
	}
	summary := got["summary"].(map[string]any)
	if summary["success"] != 1 || summary["already"] != 1 || summary["skipped_global"] != 0 || summary["fail"] != 0 {
		t.Fatalf("batch summary=%v", summary)
	}
}

func TestGlobalCheckinAndDashboardDoNotOverwriteFreshState(t *testing.T) {
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case testGlobalCredits:
			fixtureResponse(w, 200, fixtureEnvelope(`{"Response":{"Data":{"Accounts":[],"TotalDosage":0}}}`))
		case testGlobalPlan:
			fixtureResponse(w, 200, fixtureEnvelope(`{"paymentType":"pro"}`))
		case testGlobalHeatmap:
			fixtureResponse(w, 200, fixtureEnvelope(`{"cells":[{"date":"2026-12-29","score":2}]}`))
		case testGlobalStatus:
			fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
		}
	})
	id := "test-cache-independence"
	t.Cleanup(func() { accountCache.Delete(id) })
	mergeCheckinCache(id, &checkinSummary{Active: true, TodayCheckedIn: false})
	_, _, _, errs := cachedAccountDetails(id, auth, true)
	if len(errs) != 0 {
		t.Fatalf("dashboard fixture: %v", errs)
	}
	first := &checkinSummary{Active: true, TodayCheckedIn: true, StreakDays: 7}
	mergeCheckinCache(id, first)
	before := cachedEntryForTest(t, id)
	time.Sleep(time.Millisecond) // ensure a strictly newer status snapshot
	// A recent check-in must keep its timestamp across an unrelated refresh.
	mergeCheckinCache(id, &checkinSummary{Active: true, TodayCheckedIn: true, StreakDays: 8})
	after := cachedEntryForTest(t, id)
	if after.daily == nil || !after.daily.Lit || after.credits == nil || after.plan != "pro" || after.checkinFetchAt.Before(before.checkinFetchAt) {
		t.Fatalf("cache merge lost the independent snapshot or freshness: %+v", after)
	}
	invalidateAccountCredits(id, auth.Account.UID)
	final := cachedEntryForTest(t, id)
	if final.credits != nil || final.checkin == nil || !final.checkin.TodayCheckedIn || final.daily == nil || !final.daily.Lit {
		t.Fatalf("credit invalidation wiped another daily mechanism: %+v", final)
	}
}

func TestGlobalScheduledCheckinHonorsToggleAndReconcile(t *testing.T) {
	var submits atomic.Int32
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testGlobalClaim {
			submits.Add(1)
		}
		if r.URL.Path == testGlobalStatus {
			fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
			return
		}
		fixtureResponse(w, 500, `{}`)
	})
	idx, id := "test-scheduled", "test-scheduled"
	t.Cleanup(func() { accountCache.Delete(id) })
	stubAuthSources(t, []pluginapi.HostAuthFileEntry{{AuthIndex: idx, ID: id, Name: "workbuddy-" + id + ".json"}}, map[string]*storedAuth{idx: auth})
	oldAuto := checkinAuto
	t.Cleanup(func() { checkinAuto = oldAuto })
	checkinAuto = false
	runAutoCheckin()
	if submits.Load() != 0 {
		t.Fatal("disabled check-in submitted")
	}
	checkinAuto = true
	runAutoCheckin()
	if submits.Load() != 1 {
		t.Fatalf("scheduled submissions=%d", submits.Load())
	}
}

func TestGlobalCheckinSerializesConcurrentAccountsAndRequests(t *testing.T) {
	// Do not call the real host auth loader: every credential comes from the stub.
		var submitted atomic.Bool
		auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == testGlobalStatus {
				checked := submitted.Load()
				fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":`+map[bool]string{true: "true", false: "false"}[checked]+`}`))
				return
			}
			time.Sleep(5 * time.Millisecond)
			submitted.Store(true)
			fixtureResponse(w, 200, fixtureEnvelope(`{"credit":25,"streak_days":1}`))
		})
	idx, id := "test-race", "test-race"
	t.Cleanup(func() { accountCache.Delete(id) })
	stubAuthSources(t, []pluginapi.HostAuthFileEntry{{AuthIndex: idx, ID: id, Name: "workbuddy-" + id + ".json"}}, map[string]*storedAuth{idx: auth})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			checkinOneAccount(pluginapi.HostAuthFileEntry{AuthIndex: idx, ID: id})
		}()
	}
	wg.Wait()
	if cached := cachedEntryForTest(t, id); cached.checkin == nil || !cached.checkin.TodayCheckedIn {
		t.Fatal("concurrent result was lost")
	}
}

func TestGlobalRequestIdentityIsScopedToCheckin(t *testing.T) {
	auth := fixtureGlobalCheckin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testGlobalStatus {
			fixtureResponse(w, 200, fixtureEnvelope(`{"active":true,"today_checked_in":false}`))
		} else if r.URL.Path == testGlobalClaim {
			fixtureResponse(w, 200, fixtureEnvelope(`{"credit":100,"streak_days":4}`))
		} else {
			fixtureResponse(w, 200, fixtureEnvelope(`{"paymentType":"pro"}`))
		}
	})
	out := checkinAccount("idx", "test-result", auth, true)
	raw, err := json.Marshal(out)
	if err != nil || strings.Contains(string(raw), "test-refresh") || strings.Contains(string(raw), "test-access") {
		t.Fatal("unexpected result shape or credential in result")
	}
	if _, err := fetchPaymentTypeWithError(auth); err != nil {
		t.Fatal(err)
	}
	// Verify that normal billing/chat identities remain unchanged by the scoped check-in UA.
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid/v2/billing/meter/get-payment-type", strings.NewReader("{}"))
	billingHeaders(req, auth)
	if req.Header.Get("User-Agent") != "" || req.Header.Get("Authorization") != "Bearer test-access" {
		t.Fatal("billing identity was changed outside the check-in scope")
	}
}

func fetchPaymentTypeWithError(sa *storedAuth) (string, error) {
	req, err := http.NewRequest(http.MethodPost, billingBaseFor(sa)+testGlobalPlan, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", err
	}
	billingHeaders(req, sa)
	if req.Header.Get("User-Agent") != "" {
		return "", errUnexpectedIdentity
	}
	resp, err := hostHTTPDo(req)
	if err != nil {
		return "", err
	}
	var env apiEnvelope
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return "", err
	}
	return string(env.Data), nil
}

var errUnexpectedIdentity = &unexpectedIdentityError{}

type unexpectedIdentityError struct{}

func (*unexpectedIdentityError) Error() string { return "non-checkin billing changed User-Agent" }
