package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func setTestExclusions(t *testing.T, ids ...string) {
	t.Helper()
	if err := mutateState(func(st *wbStateFile) error { st.ExcludedModels = ids; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestGlobalExclusionsNormalizeValidateAndPersist(t *testing.T) {
	useTempStateDir(t)
	stubReloadTarget(t, "http://not-used.invalid", false)
	if err := updateRealmSettings(realmCN, mmSettings{Disabled: []string{"keep-disabled"}, Prefix: mmPrefixState{On: true, Val: "china/"}}); err != nil {
		t.Fatal(err)
	}
	post := func(body string) map[string]any {
		return handleModelExclusionsPost(pluginapi.ManagementRequest{Body: []byte(body)})
	}
	out := post(`{"excluded_models":["  GLM-5.3 ","glm-5.3","CN/GLM-5.3","china/MODEL-X","vendor/model:v1+beta@x"]}`)
	want := []string{"glm-5.3", "cn/glm-5.3", "china/model-x", "vendor/model:v1+beta@x"}
	if out["error"] != nil || !reflect.DeepEqual(out["excluded_models"], want) {
		t.Fatalf("save = %#v", out)
	}
	for _, body := range []string{`{}`, `null`, `{"excluded_models":null}`, `{"excluded_models":"glm"}`, `{"excluded_models":["*"]}`, `{"excluded_models":["a?b"]}`, `{"excluded_models":["a\nb"]}`, `{"excluded_models":["a b"]}`, `{"excluded_models":[""]}`, `{"excluded_models":["cn/"]}`} {
		if got := post(body); got["error"] == nil {
			t.Fatalf("accepted invalid input %s", body)
		}
	}
	resetModelsConfigCaches()
	st, err := loadState()
	if err != nil || !reflect.DeepEqual(st.ExcludedModels, want) || !reflect.DeepEqual(st.Realm[realmCN].Disabled, []string{"keep-disabled"}) {
		t.Fatalf("persisted state = %+v, %v", st, err)
	}
	tooMany := make([]string, maxExcludedModels+1)
	if _, err := normalizeExcludedModels(tooMany, st); err == nil {
		t.Fatal("accepted excessive entries")
	}
	if _, err := normalizeExcludedModels([]string{strings.Repeat("x", 257)}, st); err == nil {
		t.Fatal("accepted excessive ID length")
	}
	if got := post(`{"excluded_models":[]}`); !reflect.DeepEqual(got["excluded_models"], []string{}) {
		t.Fatalf("explicit clear = %#v", got)
	}
}

func TestGlobalExclusionsEndpointReloadAndCatalogContract(t *testing.T) {
	useTempStateDir(t)
	origAccounts := mmAccountsForRealmFn
	mmAccountsForRealmFn = func(string) []string { return nil }
	t.Cleanup(func() { mmAccountsForRealmFn = origAccounts })
	rr := &reloadRecorder{}
	srv := rr.start(t)
	stubReloadTarget(t, srv.URL, true)
	out := handleModelExclusionsPost(pluginapi.ManagementRequest{Headers: http.Header{"Authorization": {"Bearer fake-mgmt"}}, Body: []byte(`{"excluded_models":["GLM-5.3"]}`)})
	if out["error"] != nil || out["reload"].(mmReloadResult).Status != "ok" || len(rr.snapshot()) != 1 {
		t.Fatalf("reload = %#v, calls=%+v", out, rr.snapshot())
	}
	raw, err := handleManagement(mustJSON(pluginapi.ManagementRequest{Method: "GET", Path: loadedManagementBasePath() + "/plugins/" + pluginRouteID + "/models/exclusions"}))
	if err != nil {
		t.Fatal(err)
	}
	// ManagementResponse.Body is bytes on the wire; use the established type.
	var envelopeResult struct {
		Result pluginapi.ManagementResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelopeResult); err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(envelopeResult.Result.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload["excluded_models"]) != `["glm-5.3"]` || payload["realms"] == nil || payload["version"] == nil {
		t.Fatalf("GET payload: %s", envelopeResult.Result.Body)
	}
	// Exclusion does not remove selectable catalog entries.
	rows := buildModelRows(realmGlobal, nil, nil)
	found := false
	for _, row := range rows {
		if row.ID == "glm-5.3" {
			found = true
		}
	}
	if !found {
		t.Fatal("excluded entry disappeared from discovery catalog")
	}
}

func TestGlobalExclusionsBlockNamesAliasesPrefixesAndNoAuth(t *testing.T) {
	useTempStateDir(t)
	setTestExclusions(t, "glm-5.3")
	attrs := map[string]string{"model_alias": `{"friendly":"cn/GLM-5.3"}`}
	for _, model := range []string{"glm-5.3", "GLM-5.3", " cn/glm-5.3 ", "cb/glm-5.3", "friendly", "cn/friendly"} {
		_, _, err := buildRequestFailoverPool(model, "", nil, attrs)
		status, _ := upstreamStatusOf(err)
		if status != 403 || !strings.Contains(err.Error(), "exclusions") {
			t.Fatalf("%q not blocked before auth resolution: %v", model, err)
		}
	}
	for _, stream := range []bool{false, true} {
		req := executorStreamRequest{ExecutorRequest: pluginapi.ExecutorRequest{Model: "cn/GLM-5.3"}, StreamID: "async-id"}
		var err error
		if stream {
			_, err = handleExecStream(mustJSON(req))
		} else {
			_, err = handleExecExecute(mustJSON(req))
		}
		if status, _ := upstreamStatusOf(err); status != 403 {
			t.Fatalf("executor stream=%v: %v", stream, err)
		}
	}
	if err := checkModelExclusion("glm-5.3-flash", nil); err != nil {
		t.Fatalf("nonexact match blocked: %v", err)
	}
	if err := checkModelExclusion("vendor/glm-5.3", nil); err != nil {
		t.Fatalf("unrelated namespace blocked: %v", err)
	}
	out := handleModelsTest(pluginapi.ManagementRequest{Body: []byte(`{"model":"cb/glm-5.3"}`)})
	if out["status"] != 403 {
		t.Fatalf("tester did not block before auth lookup: %#v", out)
	}
}

func TestGlobalExclusionsEmissionBothRealmsAndAliases(t *testing.T) {
	useTempStateDir(t)
	setTestExclusions(t, "glm-5.3")
	modelAliasCache.Lock()
	old := modelAliasCache.byAlias
	modelAliasCache.byAlias = map[string]string{"alias": "glm-5.3"}
	modelAliasCache.Unlock()
	t.Cleanup(func() { modelAliasCache.Lock(); modelAliasCache.byAlias = old; modelAliasCache.Unlock() })
	for _, realm := range []string{realmGlobal, realmCN} {
		models := []pluginapi.ModelInfo{{ID: "glm-5.3"}, {ID: "cn/GLM-5.3"}, {ID: "alias"}, {ID: "glm-5.3-flash"}}
		got := mmFilterDisabled(models, realm)
		if len(got) != 1 || got[0].ID != "glm-5.3-flash" || models[0].ID != "glm-5.3" {
			t.Fatalf("%s emission=%+v; input=%+v", realm, got, models)
		}
	}
}

func TestGlobalExclusionsFinalBridgeBodyGuards(t *testing.T) {
	useTempStateDir(t)
	setTestExclusions(t, "blocked-fallback")
	calls := 0
	restore := setDirectTransport(exhaustedMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(req.Body)
		if string(body) != `{"model":"allowed"}` {
			t.Fatalf("request body changed: %s", body)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	}))
	defer restore()
	for _, stream := range []bool{false, true} {
		req, _ := http.NewRequest("POST", "https://fake.invalid/v2/chat/completions", strings.NewReader(`{"model":"blocked-fallback"}`))
		var err error
		if stream {
			_, _, _, err = hostHTTPDoStream(req)
		} else {
			_, err = hostHTTPDo(req)
		}
		if status, _ := upstreamStatusOf(err); status != 403 {
			t.Fatalf("stream=%v error=%v", stream, err)
		}
	}
	if calls != 0 {
		t.Fatalf("excluded bridge invoked upstream %d times", calls)
	}
	req, _ := http.NewRequest("POST", "https://fake.invalid/v2/chat/completions", strings.NewReader(`{"model":"allowed"}`))
	if _, err := hostHTTPDo(req); err != nil || calls != 1 {
		t.Fatalf("allowed request: calls=%d err=%v", calls, err)
	}
}

func TestGlobalExclusionsPaidFallbackNoConfigOrChatAcrossExecutors(t *testing.T) {
	for _, mode := range []string{"nonstream", "syncstream", "asyncstream"} {
		t.Run(mode, func(t *testing.T) {
			f := newBillingFixture(t)
			setTestExclusions(t, paidFlashModel)
			until := time.Now().Add(time.Hour)
			f.answer = func(c billingTestCall) (int, string, error) { return 429, freeLimitReply(until), nil }
			_ = f.execute(t, mode)
			if len(f.calls) != 2 || f.configs != 0 {
				t.Fatalf("calls=%+v configs=%d", f.calls, f.configs)
			}
			for _, call := range f.calls {
				if call.Model != freeFlashModel {
					t.Fatalf("excluded paid model invoked: %+v", call)
				}
			}
			c := &failoverCandidate{AuthID: "fp-a", Auth: f.auths["fp-a"], FreeModel: freeFlashModel, RateModel: paidFlashModel, PaidFallback: true}
			if billingCandidateReady(context.Background(), c) || f.configs != 0 {
				t.Fatal("excluded paid candidate triggered config lookup")
			}
		})
	}
}

func TestGlobalExclusionsCorruptAndUnreadableStateFailClosed(t *testing.T) {
	useTempStateDir(t)
	if err := os.WriteFile(wbStatePath(), []byte(`{"excluded_models":["glm-5.3"],`), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		resetModelsConfigCaches()
		if status, _ := upstreamStatusOf(checkModelExclusion("anything", nil)); status != 503 {
			t.Fatal("corrupt state silently unexcluded models")
		}
		if models := mmFilterDisabled(wbModels(), realmGlobal); len(models) != 0 {
			t.Fatal("corrupt state advertised unrestricted models")
		}
	}
	if _, err := os.Stat(wbStatePath()); err != nil {
		t.Fatalf("original corrupt file removed: %v", err)
	}
	if _, err := os.Stat(wbStatePath() + ".corrupt"); err != nil {
		t.Fatalf("recovery copy absent: %v", err)
	}
}

func TestGlobalExclusionsManagementMutationAuthAndRateGuard(t *testing.T) {
	useTempStateDir(t)
	stubReloadTarget(t, "http://unused.invalid", false)
	managementAPIKeyMu.Lock()
	oldKey := managementAPIKey
	managementAPIKey = "fake-exclusion-key"
	managementAPIKeyMu.Unlock()
	mgmtRateLimitMu.Lock()
	oldRates := mgmtRateLimit
	mgmtRateLimit = map[string]*mgmtRateEntry{}
	mgmtRateLimitMu.Unlock()
	t.Cleanup(func() {
		managementAPIKeyMu.Lock()
		managementAPIKey = oldKey
		managementAPIKeyMu.Unlock()
		mgmtRateLimitMu.Lock()
		mgmtRateLimit = oldRates
		mgmtRateLimitMu.Unlock()
	})
	request := func(key string) int {
		t.Helper()
		headers := http.Header{"X-Real-Ip": {"exclusions-test"}}
		if key != "" {
			headers.Set("Authorization", "Bearer "+key)
		}
		raw, err := handleManagement(mustJSON(pluginapi.ManagementRequest{Method: "POST", Path: loadedManagementBasePath() + "/plugins/" + pluginRouteID + "/models/exclusions", Headers: headers, Body: []byte(`{"excluded_models":["glm-5.3"]}`)}))
		if err != nil {
			t.Fatal(err)
		}
		var env struct {
			Result pluginapi.ManagementResponse `json:"result"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		return env.Result.StatusCode
	}
	if status := request(""); status != 401 {
		t.Fatalf("no credential status %d", status)
	}
	if status := request("wrong"); status != 403 {
		t.Fatalf("wrong credential status %d", status)
	}
	st, err := loadState()
	if err != nil || len(st.ExcludedModels) != 0 {
		t.Fatalf("unauthorized mutation: %+v %v", st, err)
	}
	if status := request("fake-exclusion-key"); status != 200 {
		t.Fatalf("authorized status %d", status)
	}
	for i := 0; i < mgmtRateLimitCapacity; i++ {
		request("wrong")
	}
	if status := request("fake-exclusion-key"); status != 429 {
		t.Fatalf("rate guard status %d", status)
	}
}

func TestGlobalExclusionsFailedMutationNeverPublishesClear(t *testing.T) {
	useTempStateDir(t)
	setTestExclusions(t, "glm-5.3")
	if err := mutateState(func(st *wbStateFile) error {
		st.ExcludedModels = nil
		return errors.New("deliberate callback failure")
	}); err == nil {
		t.Fatal("callback error lost")
	}
	if status, _ := upstreamStatusOf(checkModelExclusion("glm-5.3", nil)); status != 403 {
		t.Fatal("failed callback published exclusion clear")
	}
	// Force the final atomic rename to fail, even when tests run as root, by
	// temporarily replacing the target with a directory. Restore the original
	// persisted file before asking the cache to read again.
	path := wbStatePath()
	err := mutateState(func(st *wbStateFile) error {
		st.ExcludedModels = nil
		if err := os.Rename(path, path+".saved"); err != nil {
			return err
		}
		return os.Mkdir(path, 0700)
	})
	if removeErr := os.Remove(path); removeErr != nil {
		t.Fatal(removeErr)
	}
	if restoreErr := os.Rename(path+".saved", path); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil {
		t.Fatal("expected atomic write failure")
	}
	if status, _ := upstreamStatusOf(checkModelExclusion("glm-5.3", nil)); status != 403 {
		t.Fatal("failed atomic write published exclusion clear")
	}
}

func TestGlobalExclusionsOpaqueNamespaceSurvivesPrefixChanges(t *testing.T) {
	useTempStateDir(t)
	stubReloadTarget(t, "http://unused.invalid", false)
	for _, prefixOn := range []bool{false, true, false} {
		if err := updateRealmSettings(realmGlobal, mmSettings{Prefix: mmPrefixState{On: prefixOn, Val: "vendor/"}}); err != nil {
			t.Fatal(err)
		}
		out := handleModelExclusionsPost(pluginapi.ManagementRequest{Body: []byte(`{"excluded_models":[" Vendor/Model-X "]}`)})
		if !reflect.DeepEqual(out["excluded_models"], []string{"vendor/model-x"}) {
			t.Fatalf("namespace changed: %#v", out)
		}
		if status, _ := upstreamStatusOf(checkCanonicalModelExclusion("vendor/model-x")); status != 403 {
			t.Fatal("canonical namespace exclusion lost")
		}
		if err := checkCanonicalModelExclusion("model-x"); err != nil {
			t.Fatalf("unrelated bare ID excluded: %v", err)
		}
		if err := checkModelExclusion("model-x", nil); err != nil {
			t.Fatalf("stored namespace reinterpreted by prefix: %v", err)
		}
	}
}
