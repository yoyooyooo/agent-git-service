package forgejointegration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExplicitRepositoriesRetireUnmappedTargetsWithoutLegacyFallback(t *testing.T) {
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(500) }))
	defer provider.Close()
	cfg := Config{Enabled: true, ExplicitRepositoriesOnly: true, BaseURL: provider.URL, Token: "fixture-token", DefaultOwner: "source", AutoPullRequest: true, DefaultBaseBranch: "main"}
	i := New(cfg, NewHTTPClient(provider.URL, "fixture-token"), nil)
	if _, found, err := i.cfg.resolveTarget("source/retired"); err != nil || found {
		t.Fatalf("implicit target accepted: found=%v err=%v", found, err)
	}
	if required, err := i.ValidatePullRequestProjection("source/retired", "feature", "main"); err != nil || required {
		t.Fatalf("retired projection required: %v %v", required, err)
	}
	if _, err := i.EnsurePullRequest(context.Background(), PullRequestSyncRequest{RepoFullName: "source/retired", Head: "feature", Base: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := i.HandlePushWithResult(context.Background(), PushEvent{RepoFullName: "source/retired", Changes: []RefChange{{Ref: "refs/heads/main", After: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := i.RemoteURLForRepo("source/retired"); err == nil {
		t.Fatal("implicit remote URL returned")
	}
	if err := i.ValidateMergeAuthorityConfiguration("source/retired"); err == nil {
		t.Fatal("unconfigured authority fell back to native merge")
	}
	if calls != 0 {
		t.Fatalf("retired repository reached provider: %d", calls)
	}
	cfg.ExplicitRepositoriesOnly = false
	legacy := New(cfg, nil, nil)
	if target, found, err := legacy.cfg.resolveTarget("source/legacy"); err != nil || !found || target.Owner != "source" || !target.AutoPR {
		t.Fatalf("legacy default mapping changed: %+v %v %v", target, found, err)
	}
}

func TestRepositoryPublicationNeverOpensNativeMergeFallback(t *testing.T) {
	old := map[string]RepoMapping{"source/widget": {Owner: "team", Repo: "widget", BaseBranch: "main"}}
	next := map[string]RepoMapping{"source/widget": {Owner: "team", Repo: "widget", BaseBranch: "main", DelegatedMergeMethod: "fast-forward-only", FastForwardAck: true}}
	for switchAfter := 0; switchAfter < 8; switchAfter++ {
		i := New(Config{Enabled: true, ExplicitRepositoriesOnly: true, AutoPullRequest: true}, nil, nil)
		reads := 0
		i.SetRepositoryMapReader(func() map[string]RepoMapping {
			reads++
			if reads <= switchAfter {
				return old
			}
			return next
		})
		err := i.ValidateMergeAuthorityConfiguration("source/widget")
		method, configured := i.ConfiguredMergeMethod("source/widget")
		if err == nil && (!configured || method != "fast-forward-only") {
			t.Fatalf("publish opened fallback at read %d", switchAfter)
		}
	}
}
