package integrations

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
)

func repositoryStoreFixture(t *testing.T) (*RepositoryStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "integrations.yaml")
	raw := []byte(`# retain this operator comment
forgejo:
  enabled: true
  explicit_repositories_only: true
  repository_onboarding_enabled: true
  base_url: https://provider.example.test
  token_file: /fixture/operator-owned-token-reference
  authority_policy:
    enabled: true
    integration_bot: fixture-bot
    webhook_url: https://native.example.test/hook
  repos: {}
ci:
  default_backend: native
  repositories: {}
outbound:
  targets:
    drift:
      type: feishu_webhook
      enabled: true
      webhook_url: https://hooks.example.test/drift
  events:
    projection_drift:
      enabled: true
      targets: [drift]
`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewRepositoryStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return store, path
}

func TestRepositoryStorePublishesOneDurableImmutableGeneration(t *testing.T) {
	s, path := repositoryStoreFixture(t)
	old := s.Snapshot()
	enabled := true
	checks := []string{}
	mapping := ForgejoRepoConfig{Owner: "provider", Repo: "widget", Enabled: &enabled, BaseBranch: "main", AutoPR: &enabled, DelegatedMergeMethod: "fast-forward-only", FastForwardAck: &enabled}
	binding := cibackend.Binding{Backend: "native", Repository: "provider/widget", RequiredChecks: &checks}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	mismatch := make(chan bool, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			snapshot := s.Snapshot()
			_, a := snapshot.Mappings["source/widget"]
			_, b := snapshot.Config.CI.Repositories["source/widget"]
			if a != b {
				select {
				case mismatch <- true:
				default:
				}
				return
			}
		}
	}()
	expected, release, err := s.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = s.Commit(expected, "source/widget", mapping, binding)
	release()
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-mismatch:
		t.Fatal("partially published mapping and CI generation")
	default:
	}
	if len(old.Mappings) != 0 || len(old.Config.CI.Repositories) != 0 {
		t.Fatal("previous snapshot mutated")
	}
	if s.Snapshot() == old || len(s.ForgejoMappings()) != 1 || len(s.CIBindings()) != 1 {
		t.Fatal("new runtime snapshot not published")
	}
	raw, _ := os.ReadFile(path)
	if !bytes.Contains(raw, []byte("# retain this operator comment")) || !bytes.Contains(raw, []byte("/fixture/operator-owned-token-reference")) {
		t.Fatal("unrelated configuration lost")
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal("configuration file lost owner-only mode")
	}
	restarted, err := NewRepositoryStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.ForgejoMappings()["source/widget"].DelegatedMergeMethod != "fast-forward-only" || restarted.CIBindings()["source/widget"].RequiredChecks == nil {
		t.Fatal("restart lost persistent policy")
	}
	if err = s.Commit(s.Snapshot(), "source/widget", mapping, binding); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := os.ReadFile(path)
	next, _ := os.Stat(path)
	if !bytes.Equal(raw, unchanged) || !next.ModTime().Equal(info.ModTime()) {
		t.Fatal("no-op commit rewrote file")
	}
	if err = s.Commit(old, "source/widget", mapping, binding); !errors.Is(err, ErrRepositoryConfigurationChanged) {
		t.Fatal("stale generation committed")
	}
}

func TestRepositoryStoreDetectsExternalEditAndHonorsCancellation(t *testing.T) {
	s, path := repositoryStoreFixture(t)
	_, release, err := s.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err = s.Begin(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked apply ignored cancellation: %v", err)
	}
	release()
	raw, _ := os.ReadFile(path)
	raw = append(raw, []byte("\n# independent edit\n")...)
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Begin(context.Background()); !errors.Is(err, ErrRepositoryConfigurationChanged) {
		t.Fatalf("external edit accepted: %v", err)
	}
	if err = s.Commit(s.Snapshot(), "source/widget", ForgejoRepoConfig{}, cibackend.Binding{}); !errors.Is(err, ErrRepositoryConfigurationChanged) {
		t.Fatalf("external config overwritten: %v", err)
	}
	actual, _ := os.ReadFile(path)
	if !bytes.Equal(raw, actual) {
		t.Fatal("external file changed")
	}
}

func TestRepositoryStoreRejectsSymlinkAndSharedFile(t *testing.T) {
	_, path := repositoryStoreFixture(t)
	link := filepath.Join(t.TempDir(), "link.yaml")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRepositoryStore(link); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRepositoryStore(path); err == nil {
		t.Fatal("shared config accepted")
	}
}

func TestRepositoryStoreSerializesIndependentManagers(t *testing.T) {
	first, path := repositoryStoreFixture(t)
	second, err := NewRepositoryStore(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, release, err := first.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, err = second.Begin(ctx); !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("independent manager bypassed file lock: %v", err)
	}
	checks := []string{}
	if err = first.Commit(snapshot, "source/widget", ForgejoRepoConfig{Owner: "provider", Repo: "widget"}, cibackend.Binding{Backend: "native", RequiredChecks: &checks}); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	if _, _, err = second.Begin(context.Background()); !errors.Is(err, ErrRepositoryConfigurationChanged) {
		t.Fatalf("second manager reused stale snapshot: %v", err)
	}
}
