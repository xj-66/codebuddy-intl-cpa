package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type billingTestCall struct {
	UID, Model string
	Body       map[string]any
}
type billingTestFixture struct {
	streamError bool
	auths       map[string]*storedAuth
	calls       []billingTestCall
	configs     int
	config      string
	answer      func(billingTestCall) (int, string, error)
}

func paidConfig(allowed bool) string {
	return fmt.Sprintf(`{"code":0,"data":{"models":[{"id":"%s","credits":"x0.00"},{"id":"%s","credits":"x0.11"}],"productFeaturesConfig":{"ModelRateLimitCap":{"lines":[{"freeId":"%s","paidId":"%s","allowPaidSwitch":%t}]}}}}`, freeFlashModel, paidFlashModel, freeFlashModel, paidFlashModel, allowed)
}

func freeLimitReply(until time.Time) string {
	return fmt.Sprintf(`{"code":6004,"msg":"usage exceeds frequency limit, your usage will reset at %s UTC+0"}`, until.UTC().Format("2006-01-02 15:04:05"))
}

func billingSuccess(model string) string {
	credit := 0.0
	if model == paidFlashModel {
		credit = 0.11
	}
	return fmt.Sprintf("data: {\"id\":\"billing-test\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":1,\"credit\":%v}}\n\ndata: [DONE]\n\n", model, credit)
}

// Every HTTP call is intercepted. These tests never use real credentials or
// reach an external endpoint, including when a paid model is selected.
func newBillingFixture(t *testing.T) *billingTestFixture {
	t.Helper()
	t.Setenv("WORKBUDDY_DATA_DIR", t.TempDir())
	f := &billingTestFixture{auths: map[string]*storedAuth{}, config: paidConfig(true)}
	oldRoundRobin := freePaidRoundRobin.Load()
	freePaidRoundRobin.Store(0)
	t.Cleanup(func() { freePaidRoundRobin.Store(oldRoundRobin) })
	var files []pluginapi.HostAuthFileEntry
	for _, id := range []string{"fp-a", "fp-b"} {
		sa := &storedAuth{Auth: storedTokens{Domain: "www.codebuddy.ai", AccessToken: "fake-test-token"}, Account: storedAccount{UID: id}}
		f.auths[id] = sa
		files = append(files, testAuthEntry(id, id, false))
		paidSwitchCache.Delete("global:" + id)
		for _, key := range []string{id, "workbuddy-" + id + ".json"} {
			for _, model := range []string{"", freeFlashModel, paidFlashModel} {
				k := key
				if model != "" {
					k = modelCooldownKey(key, model)
				}
				resetAuthCooldown(k)
				t.Cleanup(func() { resetAuthCooldown(k) })
			}
		}
		t.Cleanup(func() { paidSwitchCache.Delete("global:" + id) })
	}
	stubAuthSources(t, files, f.auths)
	oldAuto := freePaidAuto.Load()
	freePaidAuto.Store(true)
	t.Cleanup(func() { freePaidAuto.Store(oldAuto) })
	oldUsage := usageStore
	usageStore = &requestUsageStore{perDay: map[string]map[string]*dayAgg{}}
	t.Cleanup(func() { usageStore = oldUsage })
	oldEmit := streamEmitSource
	streamEmitSource = func(string, []byte) error { return nil }
	t.Cleanup(func() { streamEmitSource = oldEmit })
	restore := setDirectTransport(exhaustedMockTransport(func(r *http.Request) (*http.Response, error) {
		status, body := 200, ""
		switch r.URL.Path {
		case "/v3/config":
			if r.Method != "GET" {
				t.Errorf("config method %s", r.Method)
			}
			f.configs++
			body = f.config
		case "/v2/chat/completions":
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				return nil, err
			}
			model, _ := b["model"].(string)
			call := billingTestCall{UID: r.Header.Get("X-User-Id"), Model: model, Body: b}
			f.calls = append(f.calls, call)
			var err error
			status, body, err = f.answer(call)
			if err != nil {
				return nil, err
			}
		default:
			t.Errorf("unexpected outbound HTTP: %s", r.URL.Path)
			return nil, errors.New("test blocked unexpected HTTP")
		}
		var reader io.Reader = strings.NewReader(body)
		if f.streamError && strings.HasSuffix(r.URL.Path, "/v2/chat/completions") && status == 200 {
			reader = &billingReadError{Reader: reader}
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(reader)}, nil
	}))
	t.Cleanup(restore)
	return f
}

func (f *billingTestFixture) execute(t *testing.T, mode string) error {
	t.Helper()
	req := executorStreamRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: "cb/" + freeFlashModel, AuthID: "fp-a", StorageJSON: storageJSONForAuth(f.auths["fp-a"]), Payload: []byte(`{"model":"cb/deepseek-v4.1-flash","messages":[{"role":"system","content":"test"},{"role":"user","content":"hello"}]}`)}}
	raw, _ := json.Marshal(req)
	switch mode {
	case "nonstream":
		_, err := handleExecExecute(raw)
		return err
	case "syncstream":
		_, err := handleExecStream(raw)
		return err
	default:
		pool, storage, err := buildRequestFailoverPool(req.Model, req.AuthID, req.StorageJSON)
		if err != nil {
			return err
		}
		req.StreamID = "billing-test-stream"
		body := prepareUpstreamBody(req.Payload, nil, f.auths["fp-a"], freeFlashModel)
		pumpWithFailover(context.Background(), nil, req, body, freeFlashModel, "fp-a", time.Now(), false, pool.ordered(storage))
		return nil
	}
}

type billingReadError struct{ io.Reader }

func (r *billingReadError) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func callIDs(calls []billingTestCall) []string {
	var ids []string
	for _, c := range calls {
		ids = append(ids, c.UID+"/"+c.Model)
	}
	return ids
}

func TestFreePaidExecutorsPreferAllFreeThenCreditsAndReset(t *testing.T) {
	for _, mode := range []string{"nonstream", "syncstream", "asyncstream"} {
		t.Run(mode, func(t *testing.T) {
			f := newBillingFixture(t)
			until := time.Now().Add(2 * time.Hour).Truncate(time.Second)
			recovered := false
			f.answer = func(c billingTestCall) (int, string, error) {
				if c.Model == freeFlashModel && !recovered {
					return 429, strings.Replace(freeLimitReply(until), "usage exceeds", strings.Repeat("vendor detail ", 25)+"usage exceeds", 1), nil
				}
				return 200, billingSuccess(c.Model), nil
			}
			if err := f.execute(t, mode); err != nil {
				t.Fatal(err)
			}
			want := []string{"fp-a/" + freeFlashModel, "fp-b/" + freeFlashModel, "fp-a/" + paidFlashModel}
			if !reflect.DeepEqual(callIDs(f.calls), want) {
				t.Fatalf("order %v", callIDs(f.calls))
			}
			if f.configs != 1 {
				t.Fatalf("vendor policy checks=%d", f.configs)
			}
			// Switching changes only the model; messages/session/tool parameters
			// are preserved. The original body must not become permanently paid.
			first, last := f.calls[0].Body, f.calls[2].Body
			delete(first, "model")
			delete(last, "model")
			if !reflect.DeepEqual(first, last) {
				t.Fatal("billing switch changed request parameters")
			}
			records := usageStore.ringSnapshot()
			if len(records) != 1 || records[0].Failed || records[0].Model != paidFlashModel || records[0].Credit != 0.11 || records[0].Alias != "cb/"+freeFlashModel {
				t.Fatalf("incorrect paid accounting: %+v", records)
			}
			// Simulate a process reload: deadlines must come back from disk.
			modelsStateMu.Lock()
			modelsStateCache = nil
			modelsStateMu.Unlock()
			f.calls = nil
			if err := f.execute(t, mode); err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != 1 || f.calls[0].Model != paidFlashModel {
				t.Fatalf("forgot persisted free reset: %v", callIDs(f.calls))
			}
			if err := mutateState(func(s *wbStateFile) error {
				for k, v := range s.FreeModelLimits {
					v.FreeUntil = time.Now().Add(-time.Second)
					s.FreeModelLimits[k] = v
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			recovered = true
			f.calls = nil
			if err := f.execute(t, mode); err != nil {
				t.Fatal(err)
			}
			if got := callIDs(f.calls); !reflect.DeepEqual(got, []string{"fp-a/" + freeFlashModel}) {
				t.Fatalf("did not return to free at reset: %v", got)
			}
			records = usageStore.ringSnapshot()
			if records[len(records)-1].Model != freeFlashModel || records[len(records)-1].Credit != 0 {
				t.Fatalf("free usage mislabelled: %+v", records[0])
			}
		})
	}
}

func TestFreePaidUsesFreePeerWithoutCatalogOrCredits(t *testing.T) {
	f := newBillingFixture(t)
	until := time.Now().Add(time.Hour)
	f.answer = func(c billingTestCall) (int, string, error) {
		if c.UID == "fp-a" {
			return 429, freeLimitReply(until), nil
		}
		return 200, billingSuccess(c.Model), nil
	}
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	if got := callIDs(f.calls); !reflect.DeepEqual(got, []string{"fp-a/" + freeFlashModel, "fp-b/" + freeFlashModel}) || f.configs != 0 {
		t.Fatalf("spent credits while peer was free: %v, configs=%d", got, f.configs)
	}
}

func TestFreePaidNeverSpendsOnUnconfirmedOrAmbiguousFailures(t *testing.T) {
	for _, mode := range []string{"nonstream", "syncstream", "asyncstream"} {
		for _, kind := range []string{"ordinary429", "noreset", "expiredreset", "server500", "empty200", "transport", "partial"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				f := newBillingFixture(t)
				f.answer = func(c billingTestCall) (int, string, error) {
					switch kind {
					case "ordinary429":
						return 429, `{"code":6004,"msg":"too many requests"}`, nil
					case "noreset":
						return 429, `{"code":6004,"msg":"free quota exhausted"}`, nil
					case "expiredreset":
						return 429, freeLimitReply(time.Now().Add(-time.Hour)), nil
					case "server500":
						return 500, freeLimitReply(time.Now().Add(time.Hour)), nil
					case "empty200":
						return 200, "", nil
					case "transport":
						return 0, "", errors.New("simulated connection reset")
					default:
						return 200, "data: {\"id\":\"partial\",\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", nil
					}
				}
				_ = f.execute(t, mode)
				for _, c := range f.calls {
					if c.Model != freeFlashModel {
						t.Fatalf("unsafe paid replay on %s: %+v", kind, f.calls)
					}
				}
				if f.configs != 0 {
					t.Fatalf("queried paid policy without a confirmed free window: %d", f.configs)
				}
				if kind == "empty200" || kind == "transport" || kind == "partial" {
					if len(f.calls) != 1 {
						t.Fatalf("ambiguous request replayed %d times", len(f.calls))
					}
				}
			})
		}
	}
}

func TestFreePaidRequiresCurrentVendorPermissionAndPrice(t *testing.T) {
	for _, cfg := range []string{paidConfig(false), strings.ReplaceAll(paidConfig(true), "x0.00", "x0.20"), strings.ReplaceAll(paidConfig(true), "x0.11", "unknown"), `{"code":0,"data":{}}`, `not-json`} {
		t.Run(cfg, func(t *testing.T) {
			f := newBillingFixture(t)
			f.config = cfg
			f.answer = func(c billingTestCall) (int, string, error) {
				return 429, freeLimitReply(time.Now().Add(time.Hour)), nil
			}
			_ = f.execute(t, "nonstream")
			if len(f.calls) != 2 {
				t.Fatalf("paid without a current vendor grant: %v", callIDs(f.calls))
			}
		})
	}
}

func TestFreePaidCreditExhaustionCannotBlockFreeAfterReset(t *testing.T) {
	f := newBillingFixture(t)
	until := time.Now().Add(time.Hour)
	f.answer = func(c billingTestCall) (int, string, error) {
		if c.Model == paidFlashModel {
			return 402, `{"code":14018,"msg":"Credits exhausted"}`, nil
		}
		return 429, freeLimitReply(until), nil
	}
	_ = f.execute(t, "nonstream")
	if len(f.calls) != 4 {
		t.Fatalf("expected two free then two paid failures: %v", callIDs(f.calls))
	}
	if err := mutateState(func(s *wbStateFile) error {
		for k, v := range s.FreeModelLimits {
			v.FreeUntil = time.Now().Add(-time.Second)
			s.FreeModelLimits[k] = v
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.answer = func(c billingTestCall) (int, string, error) { return 200, billingSuccess(c.Model), nil }
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].Model != freeFlashModel {
		t.Fatalf("empty credits suppressed restored free service: %v", callIDs(f.calls))
	}
}

func TestFreePaidRoundRobinBalancesUnscopedFreeAccountsAndKeepsAffinity(t *testing.T) {
	candidates := []*failoverCandidate{
		{AuthID: "a", Auth: &storedAuth{Account: storedAccount{UID: "a"}}, FreeModel: freeFlashModel},
		{AuthID: "b", Auth: &storedAuth{Account: storedAccount{UID: "b"}}, FreeModel: freeFlashModel},
		{AuthID: "c", Auth: &storedAuth{Account: storedAccount{UID: "c"}}, FreeModel: freeFlashModel},
	}
	resetChatSessions(t)
	freePaidRoundRobin.Store(0)
	counts := map[string]int{}
	for i := 0; i < 90; i++ {
		ordered := preferFreeCandidates("", candidates)
		counts[ordered[0].AuthID]++
	}
	for id, count := range counts {
		if count != 30 {
			t.Fatalf("unscoped free account %s selected %d times; counts=%v", id, count, counts)
		}
	}
	key := "free-paid-fairness-sticky"
	chatSessions.begin(key, accountGateKey(candidates[1]))
	ordered := preferFreeCandidates(key, []*failoverCandidate{candidates[0], candidates[1], candidates[2]})
	if ordered[0] != candidates[1] {
		t.Fatalf("session affinity was not preserved: %s", ordered[0].AuthID)
	}
}

func TestPaidFallbackWaitsForEveryFreeCandidateAndRequiresEachReset(t *testing.T) {
	f := newBillingFixture(t)
	cands := []*failoverCandidate{
		{AuthID: "fp-a", Auth: f.auths["fp-a"], FreeModel: freeFlashModel},
		{AuthID: "fp-b", Auth: f.auths["fp-b"], FreeModel: freeFlashModel},
		{AuthID: "fp-a", Auth: f.auths["fp-a"], FreeModel: freeFlashModel, PaidFallback: true, RateModel: paidFlashModel},
		{AuthID: "fp-b", Auth: f.auths["fp-b"], FreeModel: freeFlashModel, PaidFallback: true, RateModel: paidFlashModel},
	}
	until := time.Now().Add(time.Hour)
	rememberFreeLimit(cands[0], until)
	if allFreeQuotasExhausted(cands) {
		t.Fatal("one exhausted account made all free quotas appear exhausted")
	}
	rememberFreeLimit(cands[1], until)
	if !allFreeQuotasExhausted(cands) {
		t.Fatal("explicit future reset missing for an account")
	}
	ordered := preferFreeCandidates("", cands)
	if hasPendingFreeCandidate(ordered[:2], cands) {
		t.Fatal("paid fallback should be reachable after every free candidate was attempted")
	}
	if !hasPendingFreeCandidate(ordered[:1], cands) {
		t.Fatal("paid fallback bypassed a pending free candidate")
	}
}

func TestFreePaidRoundRobinRespectsRecoveryAndLoadOrder(t *testing.T) {
	candidates := []*failoverCandidate{
		{AuthID: "b", Auth: &storedAuth{Account: storedAccount{UID: "b"}}, FreeModel: freeFlashModel},
		{AuthID: "a", Auth: &storedAuth{Account: storedAccount{UID: "a"}}, FreeModel: freeFlashModel},
		{AuthID: "c", Auth: &storedAuth{Account: storedAccount{UID: "c"}}, FreeModel: freeFlashModel},
	}
	freePaidRoundRobin.Store(2)
	ordered := preferFreeCandidates("", candidates)
	if ordered[0].AuthID != "c" {
		t.Fatalf("round-robin ignored canonical account order: %s", ordered[0].AuthID)
	}
	busyOrder := ordered[1:]
	if busyOrder[0].AuthID != "a" || busyOrder[1].AuthID != "b" {
		t.Fatalf("remaining accounts are not in deterministic order: %v", []string{busyOrder[0].AuthID, busyOrder[1].AuthID})
	}
}

func TestFreePaidAffinityNeverPromotesPaidAheadOfFree(t *testing.T) {
	c1 := &failoverCandidate{AuthID: "a", Auth: &storedAuth{Account: storedAccount{UID: "a"}}, FreeModel: freeFlashModel}
	c2 := &failoverCandidate{AuthID: "b", Auth: &storedAuth{Account: storedAccount{UID: "b"}}, FreeModel: freeFlashModel}
	p1, p2 := *c1, *c2
	p1.PaidFallback = true
	p2.PaidFallback = true
	// Same physical account under the two modes; session preference cannot
	// pick its paid entry before a free peer, even if supplied out of order.
	got := preferFreeCandidates("", []*failoverCandidate{&p2, c1, &p1, c2})
	firstPaid := -1
	for i, c := range got {
		if c.PaidFallback {
			firstPaid = i
			break
		}
	}
	if firstPaid < 0 || firstPaid < 2 {
		t.Fatal("paid entry moved ahead of free")
	}
}

func TestFreeQuotaResetLocalizations(t *testing.T) {
	until := time.Date(2099, 12, 19, 10, 18, 13, 0, time.FixedZone("CST", 8*3600))
	for _, text := range []string{
		"usage exceeds frequency limit; reset at 2099-12-19 10:18:13 UTC+8",
		"当前已达到频控限制，使用该模型将收费，将在2099-12-19 10:18:13时恢复免费服务。",
		"您的使用量已超出频率限制，将在 2099-12-19 10:18:13 UTC+8 重置",
		"free quota exhausted; reset at 2099-12-19 07:48:13 UTC+05:30",
		"free usage: reset at 2099-12-18 21:18:13 GMT-5",
		"free service; reset at 2099-12-19T02:18:13Z",
	} {
		if got := confirmedFreeLimit(429, text); !got.Equal(until) {
			t.Errorf("%s -> %v want %v", text, got, until)
		}
	}
	for _, text := range []string{"free quota reset at invalid", "ordinary RPM limit reset at 2099-12-19 10:18:13 UTC+8", "free usage reset at 2099-12-19 10:18:13 UTC+99"} {
		if got := confirmedFreeLimit(429, text); !got.IsZero() {
			t.Errorf("unconfirmed quota parsed: %s -> %v", text, got)
		}
	}
}

func TestFreePaidNeverReplaysPartialWhenPaidAccountIsEligible(t *testing.T) {
	for _, mode := range []string{"nonstream", "syncstream", "asyncstream"} {
		t.Run(mode, func(t *testing.T) {
			f := newBillingFixture(t)
			rememberFreeLimit(&failoverCandidate{AuthID: "fp-a", Auth: f.auths["fp-a"], FreeModel: freeFlashModel}, time.Now().Add(time.Hour))
			f.streamError = true
			f.answer = func(c billingTestCall) (int, string, error) {
				return 200, "data: {\"id\":\"partial\",\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", nil
			}
			_ = f.execute(t, mode)
			if got := callIDs(f.calls); !reflect.DeepEqual(got, []string{"fp-b/" + freeFlashModel}) || f.configs != 0 {
				t.Fatalf("replayed partial output on a paid account: %v configs=%d", got, f.configs)
			}
			r := usageStore.ringSnapshot()
			if len(r) != 1 || !r[0].Failed {
				t.Fatalf("partial failure not recorded: %+v", r)
			}
		})
	}
}

func TestFreePaidVendorPermissionIsRefreshed(t *testing.T) {
	f := newBillingFixture(t)
	f.answer = func(c billingTestCall) (int, string, error) {
		if c.Model == freeFlashModel {
			return 429, freeLimitReply(time.Now().Add(time.Hour)), nil
		}
		return 200, billingSuccess(c.Model), nil
	}
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.config = paidConfig(false)
	for _, id := range []string{"fp-a", "fp-b"} {
		if v, ok := paidSwitchCache.Load("global:" + id); ok {
			e := v.(*paidSwitchCacheEntry)
			e.mu.Lock()
			e.Until = time.Now().Add(-time.Second)
			e.mu.Unlock()
		}
	}
	if err := f.execute(t, "nonstream"); err == nil {
		t.Fatal("expected a refusal after vendor disabled paid switching")
	}
	if len(f.calls) != 0 {
		t.Fatalf("continued paid use after policy refresh: %v", callIDs(f.calls))
	}
}

func TestFreePaidSharedRateLimitIsNotHammeredAndFreeStillResumes(t *testing.T) {
	f := newBillingFixture(t)
	f.answer = func(c billingTestCall) (int, string, error) {
		return 429, freeLimitReply(time.Now().Add(2 * time.Hour)), nil
	}
	_ = f.execute(t, "nonstream")
	if len(f.calls) != 4 {
		t.Fatalf("first refusal order: %v", callIDs(f.calls))
	}
	f.calls = nil
	_ = f.execute(t, "nonstream")
	if len(f.calls) != 0 {
		t.Fatalf("retried a precisely known paid/free limit early: %v", callIDs(f.calls))
	}
	if err := mutateState(func(s *wbStateFile) error {
		for k, v := range s.FreeModelLimits {
			v.FreeUntil = time.Now().Add(-time.Second)
			s.FreeModelLimits[k] = v
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.answer = func(c billingTestCall) (int, string, error) { return 200, billingSuccess(c.Model), nil }
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	if got := callIDs(f.calls); !reflect.DeepEqual(got, []string{"fp-a/" + freeFlashModel}) {
		t.Fatalf("paid cooldown suppressed free reset: %v", got)
	}
}

func TestFreePaidHonorsDisabledModelsAndAutoSwitch(t *testing.T) {
	for _, what := range []string{"paid-model", "auto-switch"} {
		t.Run(what, func(t *testing.T) {
			f := newBillingFixture(t)
			if what == "auto-switch" {
				freePaidAuto.Store(false)
			} else {
				if err := updateRealmSettings(realmGlobal, mmSettings{Disabled: []string{paidFlashModel}}); err != nil {
					t.Fatal(err)
				}
			}
			f.answer = func(c billingTestCall) (int, string, error) {
				return 429, freeLimitReply(time.Now().Add(time.Hour)), nil
			}
			_ = f.execute(t, "nonstream")
			if len(f.calls) != 2 || f.configs != 0 {
				t.Fatalf("disabled paid mode was used: %v configs=%d", callIDs(f.calls), f.configs)
			}
		})
	}
}

func TestFreePaidExplicitPaidRequestIsNeverChangedToFree(t *testing.T) {
	f := newBillingFixture(t)
	f.answer = func(c billingTestCall) (int, string, error) { return 200, billingSuccess(c.Model), nil }
	req := pluginapi.ExecutorRequest{Model: paidFlashModel, AuthID: "fp-a", StorageJSON: storageJSONForAuth(f.auths["fp-a"]), Payload: []byte(`{"model":"deepseek-v4.1-flash-sg","messages":[{"role":"user","content":"hello"}]}`)}
	raw, _ := json.Marshal(req)
	if _, err := handleExecExecute(raw); err != nil {
		t.Fatal(err)
	}
	if got := callIDs(f.calls); !reflect.DeepEqual(got, []string{"fp-a/" + paidFlashModel}) || f.configs != 0 {
		t.Fatalf("explicit paid request changed: %v", got)
	}
}

func TestFreePaidAccountCreditCooldownLeavesRestoredFreeUsable(t *testing.T) {
	f := newBillingFixture(t)
	markAuthCooldownReason("fp-a", time.Now().Add(time.Hour), "credits_exhausted")
	f.answer = func(c billingTestCall) (int, string, error) { return 200, billingSuccess(c.Model), nil }
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) == 0 || f.calls[0].Model != freeFlashModel {
		t.Fatalf("account credit cooldown suppressed free: %v", callIDs(f.calls))
	}
}

func TestFreePaidKeepsOrdinaryRateRecoveryProbe(t *testing.T) {
	f := newBillingFixture(t)
	for _, id := range []string{"fp-a", "fp-b"} {
		key := modelCooldownKey(id, freeFlashModel)
		markAuthCooldownReason(key, time.Now().Add(time.Minute), "429")
		cooldownMu.Lock()
		v := cooldowns[key]
		v.ProbeAt = time.Now().Add(-time.Second)
		cooldowns[key] = v
		cooldownMu.Unlock()
	}
	f.answer = func(c billingTestCall) (int, string, error) { return 200, billingSuccess(c.Model), nil }
	if err := f.execute(t, "nonstream"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].Model != freeFlashModel || f.configs != 0 {
		t.Fatalf("ordinary free recovery failed: %v", callIDs(f.calls))
	}
}
