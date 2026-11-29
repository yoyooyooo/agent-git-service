package rest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/middleware"
	"github.com/ngaut/agent-git-service/internal/onboardingtest"
	"github.com/ngaut/agent-git-service/internal/rest"
	"github.com/ngaut/agent-git-service/internal/service"
)

const onboardingPath = "/api/ext/v1/repos/source/widget/onboarding"

func onboardingRoutes(svc *service.Service) http.Handler {
	d := &rest.Deps{Svc: svc}
	r := chi.NewRouter()
	r.Get("/api/ext/v1/repos/{owner}/{repo}/onboarding", d.GetRepositoryOnboarding)
	r.Post("/api/ext/v1/repos/{owner}/{repo}/onboarding/plan", d.PlanRepositoryOnboarding)
	r.Post("/api/ext/v1/repos/{owner}/{repo}/onboarding/apply", d.ApplyRepositoryOnboarding)
	return r
}

func TestRepositoryOnboardingRESTRejectsAmbiguousEnvelope(t *testing.T) {
	f := onboardingtest.New(t, true)
	handler := onboardingRoutes(f.Svc)
	before, err := os.ReadFile(f.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, suffix, contentType, encoding string
		duplicateAuth                             bool
		want                                      int
	}{
		{name: "null", body: "null", want: 400},
		{name: "array", body: "[]", want: 400},
		{name: "multiple objects", body: "{} {}", want: 400},
		{name: "duplicate policy", body: `{"merge_method":"squash","merge_method":"fast-forward-only"}`, want: 400},
		{name: "escaped duplicate policy", body: `{"merge_method":"squash","merge_\u006dethod":"fast-forward-only"}`, want: 400},
		{name: "case alias duplicate policy", body: `{"merge_method":"squash","Merge_Method":"fast-forward-only"}`, want: 400},
		{name: "unexpected credential", body: `{"token":"fixture-secret-must-not-echo"}`, want: 400},
		{name: "plan expected fingerprint", body: `{"expected_plan":""}`, want: 400},
		{name: "plan null fingerprint", body: `{"expected_plan":null}`, want: 400},
		{name: "plan case alias fingerprint", body: `{"Expected_Plan":""}`, want: 400},
		{name: "query", body: "{}", suffix: "?provider_token=fixture-secret-must-not-echo", want: 400},
		{name: "encoding", body: "{}", encoding: "gzip", want: 400},
		{name: "duplicate authorization", body: "{}", duplicateAuth: true, want: 400},
		{name: "wrong media type", body: "{}", contentType: "text/plain", want: 415},
		{name: "bounded body", body: `{"merge_method":"` + strings.Repeat("x", 16384) + `"}`, want: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, onboardingPath+"/plan"+tc.suffix, strings.NewReader(tc.body)).WithContext(f.Context)
			contentType := tc.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			r.Header.Set("Content-Type", contentType)
			r.Header.Set("Content-Encoding", tc.encoding)
			if tc.duplicateAuth {
				r.Header["Authorization"] = []string{"Bearer one", "Bearer two"}
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-secret") {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	after, _ := os.ReadFile(f.ConfigPath)
	writes, _, pushes := f.Provider.Counts()
	if !bytes.Equal(before, after) || writes != 0 || pushes != 0 {
		t.Fatal("rejected envelope mutated configuration/provider")
	}
}

func TestRepositoryOnboardingRESTRequiresFreshNativeAdministrator(t *testing.T) {
	f := onboardingtest.New(t, true)
	handler := onboardingRoutes(f.Svc)
	delegated := service.ContextWithDelegatedSession(f.Context, db.DelegatedAgentSession{ID: "fixture-delegated", OperationName: "repo.admin"})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"anonymous", context.Background(), 401}, {"delegated administrator", delegated, 403},
	} {
		for _, mode := range []string{"status", "plan", "apply"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				method, path := http.MethodPost, onboardingPath+"/"+mode
				if mode == "status" {
					method, path = http.MethodGet, onboardingPath
				}
				r := httptest.NewRequest(method, path, strings.NewReader("{}")).WithContext(tc.ctx)
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != tc.want {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
			})
		}
	}
	if err := f.Svc.DB.Model(&db.User{}).Where("id = ?", f.Actor.ID).Update("site_admin", false).Error; err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, onboardingPath, nil).WithContext(f.Context))
	if w.Code != 403 {
		t.Fatalf("stale admin context allowed: %d %s", w.Code, w.Body.String())
	}
	writes, _, pushes := f.Provider.Counts()
	if writes != 0 || pushes != 0 {
		t.Fatal("denied identity mutated provider")
	}
}

func TestRepositoryOnboardingOpenAPIContract(t *testing.T) {
	var spec map[string]any
	if err := json.Unmarshal(rest.OpenAPISpecBytes(), &spec); err != nil {
		t.Fatal(err)
	}
	paths := spec["paths"].(map[string]any)
	for _, mode := range []string{"status", "plan", "apply"} {
		path, method := "/api/ext/v1/repos/{owner}/{repo}/onboarding", "get"
		if mode != "status" {
			path, method = path+"/"+mode, "post"
		}
		op := paths[path].(map[string]any)[method].(map[string]any)
		if op["security"] == nil {
			t.Fatal("missing native authentication", mode)
		}
		responses := op["responses"].(map[string]any)
		for _, code := range []string{"200", "403", "409", "503"} {
			if responses[code] == nil {
				t.Fatal("missing outcome", code)
			}
		}
		if mode != "status" {
			body := op["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			if body["additionalProperties"] != false {
				t.Fatal("request accepts undisclosed fields")
			}
			properties := body["properties"].(map[string]any)
			_, hasExpected := properties["expected_plan"]
			if hasExpected != (mode == "apply") {
				t.Fatal("fingerprint belongs only to apply")
			}
		}
	}
	report := spec["components"].(map[string]any)["schemas"].(map[string]any)["RepositoryOnboardingV1"].(map[string]any)
	properties := report["properties"].(map[string]any)
	for _, field := range []string{"changes", "blockers", "remaining_steps", "completed_stages"} {
		array := properties[field].(map[string]any)
		if array["type"] != "array" || array["nullable"] == true {
			t.Fatal("receipt array must be nonnull", field)
		}
	}
}

// This optional cross-repository gate consumes the built agsx executable, its
// official gh credential path, the real Node TLS transport, native token auth,
// these Go handlers, the service/store, and a real bare Git provider transport.
// Set AGSX_CONTRACT_CLI, AGSX_CONTRACT_NODE, and AGSX_CONTRACT_GH to absolute
// executable paths. No global installation, credentials, or server is used.
func TestRepositoryOnboardingCompiledCLIContract(t *testing.T) {
	cli, node, gh := os.Getenv("AGSX_CONTRACT_CLI"), os.Getenv("AGSX_CONTRACT_NODE"), os.Getenv("AGSX_CONTRACT_GH")
	if cli == "" {
		t.Skip("set AGSX_CONTRACT_CLI to run the built companion against the real handlers")
	}
	for _, path := range []string{cli, node, gh} {
		if !filepath.IsAbs(path) {
			t.Fatal("contract executable paths must be absolute")
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []string{"existing_partial_mapping", "lost_apply_response", "unmapped_native_default"} {
		t.Run(scenario, func(t *testing.T) {
			lostResponse := scenario == "lost_apply_response"
			f := onboardingtest.New(t, scenario != "unmapped_native_default")
			if scenario == "unmapped_native_default" {
				raw, err := os.ReadFile(f.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				raw = bytes.Replace(raw, []byte("default_backend: forgejo"), []byte("default_backend: native"), 1)
				if err := os.WriteFile(f.ConfigPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				f.Reload(t)
			}
			if err := f.Svc.DB.AutoMigrate(&db.Token{}); err != nil {
				t.Fatal(err)
			}
			const nativeToken = "fixture-native-onboarding-token-123456"
			if err := f.Svc.DB.Create(&db.Token{UserID: f.Actor.ID, Value: nativeToken}).Error; err != nil {
				t.Fatal(err)
			}
			handler := middleware.TokenAuth(f.Svc)(onboardingRoutes(f.Svc))
			var mu sync.Mutex
			var requests []string
			lose, inject := false, false
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				drop, extra := lose && r.URL.Path == onboardingPath+"/apply", inject
				if drop {
					lose = false
				}
				mu.Unlock()
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, r)
				body := recorder.Body.Bytes()
				for _, secret := range []string{nativeToken, "fixture-projection-token", "fixture-operator-token", "fixture-hook-secret", f.ConfigPath, f.SourcePath} {
					if bytes.Contains(body, []byte(secret)) {
						t.Error("Go response exposed credential or host path")
					}
				}
				if drop {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				if extra && recorder.Code == 200 {
					var value map[string]any
					if err := json.Unmarshal(body, &value); err != nil {
						t.Error(err)
					}
					value["provider_token"] = "fixture-response-secret-must-be-filtered"
					value["provider"] = map[string]any{"token": "fixture-response-secret-must-be-filtered"}
					body, _ = json.Marshal(value)
				}
				for name, values := range recorder.Header() {
					for _, value := range values {
						w.Header().Add(name, value)
					}
				}
				w.WriteHeader(recorder.Code)
				_, _ = w.Write(body)
			}))
			t.Cleanup(server.Close)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ca := filepath.Join(root, "fixture-ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			hosts := "127.0.0.1:\n    user: source\n    oauth_token: " + nativeToken + "\n    git_protocol: https\n"
			if err := os.WriteFile(filepath.Join(root, "hosts.yml"), []byte(hosts), 0600); err != nil {
				t.Fatal(err)
			}
			endpoint, _ := url.Parse(server.URL)
			// Port 443 is privileged on macOS. This test-only connection adapter
			// changes only the exact loopback destination port; TLS validation,
			// request bytes, responses, timeouts, and retries remain production code.
			preload := filepath.Join(root, "loopback-port.mjs")
			script := `import https from "node:https";
import { syncBuiltinESMExports } from "node:module";
const request = https.request.bind(https);
https.request = (url, options, callback) => {
  const selected = new URL(url);
  if (selected.protocol !== "https:" || selected.hostname !== "127.0.0.1" || selected.port !== "") throw new Error("contract denied non-fixture destination");
  selected.port = process.env.AGSX_CONTRACT_PORT;
  return request(selected, options, callback);
};
syncBuiltinESMExports();
`
			if err := os.WriteFile(preload, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			run := func(want int, args ...string) cliOnboardingEnvelope {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer cancel()
				arguments := append([]string{"--import", preload, cli}, args...)
				arguments = append(arguments, "--host", "127.0.0.1", "--repository", f.Repo.FullName, "--gh", gh, "--gh-config", root, "--ca-file", ca)
				cmd := exec.CommandContext(ctx, node, arguments...)
				cmd.Dir = root
				cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "AGSX_HOME=" + filepath.Join(root, "agsx"), "AGSX_CONTRACT_PORT=" + endpoint.Port(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1"}
				// nil Stdin is the null device, so commands can never wait for input.
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := cmd.Run()
				code := 0
				if err != nil {
					if exit, ok := err.(*exec.ExitError); ok {
						code = exit.ExitCode()
					} else {
						t.Fatal(err)
					}
				}
				if code != want {
					t.Fatalf("CLI exit=%d want=%d stdout=%s stderr=%s", code, want, stdout.String(), stderr.String())
				}
				for _, secret := range []string{nativeToken, "fixture-projection-token", "fixture-operator-token", "fixture-hook-secret", "fixture-response-secret-must-be-filtered", f.ConfigPath, f.SourcePath} {
					if bytes.Contains(stdout.Bytes(), []byte(secret)) || bytes.Contains(stderr.Bytes(), []byte(secret)) {
						t.Fatal("CLI exposed credential or host path")
					}
				}
				var result cliOnboardingEnvelope
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.Schema != "agsx.result.v1" {
					t.Fatal("unexpected CLI envelope")
				}
				return result
			}
			initial := run(8, "onboarding", "status")
			if initial.Error.Code != "pending" || initial.Error.Details.Onboarding.Ready {
				t.Fatal("partial mapping falsely reported ready")
			}
			if scenario == "unmapped_native_default" {
				pending := initial.Error.Details.Onboarding
				if pending.Configured || pending.Loaded || pending.Fingerprint != "" || pending.Desired.RequiredChecks != nil || len(pending.Blockers) == 0 {
					t.Fatalf("unmapped repository did not preserve honest unknown state: %+v", pending)
				}
				if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
					t.Fatal("unmapped status performed provider writes")
				}
				return
			}
			policy := []string{"--merge-method", "fast-forward-only", "--fast-forward-ack", "--required-checks", "[]"}
			before, _ := os.ReadFile(f.ConfigPath)
			plan := run(0, append([]string{"onboarding", "plan"}, policy...)...).Data
			if plan.Ready || !plan.ProviderReady || !plan.Seeded || len(plan.Blockers) != 0 || len(plan.Changes) != 1 {
				t.Fatalf("unexpected real plan %+v", plan)
			}
			planned, _ := os.ReadFile(f.ConfigPath)
			if !bytes.Equal(before, planned) {
				t.Fatal("read-only plan changed configuration")
			}
			mu.Lock()
			requests = nil
			lose = lostResponse
			mu.Unlock()
			want := 0
			if lostResponse {
				want = 6
			}
			apply := run(want, append(append([]string{"onboarding", "apply"}, policy...), "--expected-plan", plan.Fingerprint, "--apply")...)
			mu.Lock()
			observed := append([]string(nil), requests...)
			mu.Unlock()
			expected := []string{"POST " + onboardingPath + "/apply"}
			if lostResponse {
				expected = append(expected, "GET "+onboardingPath)
				if apply.Error.Code != "outcome_unknown" || apply.Error.Details.WriteAttempts != 1 || !apply.Error.Details.Readback.Onboarding.Ready {
					t.Fatalf("lost write did not preserve uncertainty with readback %+v", apply)
				}
			} else if !apply.Data.Ready || !apply.Data.Configured || !apply.Data.Loaded {
				t.Fatal("real apply not ready/loaded")
			}
			if !reflect.DeepEqual(observed, expected) {
				t.Fatalf("write replay or wrong readback: %v", observed)
			}
			status := run(0, "onboarding", "status").Data
			if !status.Ready || status.SourceSHA != f.SourceSHA || status.Desired.RequiredChecks == nil || len(*status.Desired.RequiredChecks) != 0 || len(status.RemainingSteps) == 0 {
				t.Fatal("status lost source/policy or claimed final CI acceptance")
			}
			selection, err := f.Svc.CISelection(f.Repo.FullName)
			method, configured := f.Svc.ForgejoIntegration.ConfiguredMergeMethod(f.Repo.FullName)
			if err != nil || selection.Binding.Repository != "team/widget" || selection.Binding.RequiredChecks == nil || !configured || method != "fast-forward-only" || !f.Svc.ForgejoIntegration.FastForwardAckEnabled(f.Repo.FullName) {
				t.Fatal("actual runtime selectors did not consume persisted policy")
			}
			after, _ := os.ReadFile(f.ConfigPath)
			info, _ := os.Stat(f.ConfigPath)
			if bytes.Equal(before, after) {
				t.Fatal("apply did not persist configuration")
			}
			for i := 0; i < 2; i++ {
				run(0, append(append([]string{"onboarding", "apply"}, policy...), "--expected-plan", status.Fingerprint, "--apply")...)
			}
			repeated, _ := os.ReadFile(f.ConfigPath)
			repeatedInfo, _ := os.Stat(f.ConfigPath)
			writes, _, pushes := f.Provider.Counts()
			if !bytes.Equal(after, repeated) || !info.ModTime().Equal(repeatedInfo.ModTime()) || writes != 0 || pushes != 0 {
				t.Fatal("converged repeated apply performed writes")
			}
			f.Reload(t)
			if !run(0, "onboarding", "status").Data.Ready {
				t.Fatal("persisted config did not survive reload")
			}
			mu.Lock()
			inject = true
			mu.Unlock()
			if !run(0, "onboarding", "status").Data.Ready {
				t.Fatal("safe allowlist rejected extra server diagnostics")
			}
			if err := f.Svc.DB.Model(&db.User{}).Where("id = ?", f.Actor.ID).Update("site_admin", false).Error; err != nil {
				t.Fatal(err)
			}
			denied := run(4, "onboarding", "status")
			if denied.Error.Code != "denied" {
				t.Fatal("nonadministrator was not denied")
			}
		})
	}
}

type cliOnboardingEnvelope struct {
	Schema string                       `json:"schema"`
	Data   service.RepositoryOnboarding `json:"data"`
	Error  struct {
		Code    string `json:"code"`
		Details struct {
			Onboarding    service.RepositoryOnboarding `json:"onboarding"`
			WriteAttempts int                          `json:"writeAttempts"`
			Readback      struct {
				Onboarding service.RepositoryOnboarding `json:"onboarding"`
			} `json:"readback"`
		} `json:"details"`
	} `json:"error"`
}
