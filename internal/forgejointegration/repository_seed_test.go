package forgejointegration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func seedTestGit(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func seedFixture(t *testing.T) (*RepositorySeeder, *onboardingProvider, string, string, string, string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	source := filepath.Join(root, "source.git")
	destination := filepath.Join(root, "provider.git")
	seedTestGit(t, "init", "--initial-branch=main", work)
	seedTestGit(t, "-C", work, "config", "user.name", "Fixture")
	seedTestGit(t, "-C", work, "config", "user.email", "fixture@example.test")
	if err := os.WriteFile(filepath.Join(work, "file"), []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	seedTestGit(t, "-C", work, "add", "file")
	seedTestGit(t, "-C", work, "commit", "-m", "first")
	first := seedTestGit(t, "-C", work, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(work, "file"), []byte("second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	seedTestGit(t, "-C", work, "commit", "-am", "second")
	second := seedTestGit(t, "-C", work, "rev-parse", "HEAD")
	seedTestGit(t, "clone", "--bare", work, source)
	seedTestGit(t, "init", "--bare", "--initial-branch=main", destination)
	f := &onboardingProvider{repo: &RepositoryOnboardingState{ID: 42, FullName: "team/widget", Private: true, DefaultBranch: "main", Empty: true}}
	o, _ := onboardingFixture(t, f)
	f.projectionLogin = "ags-bot"
	seeder := NewRepositorySeeder(o.integration.cfg)
	seeder.onboarding.integration.remoteRef = func(ctx context.Context, source, remote, ref string) (string, error) {
		return GitRemoteRefSHA(ctx, source, destination, ref)
	}
	seeder.push = func(ctx context.Context, request PushRequest) error {
		request.RemoteURL = destination
		err := seedGitRef(ctx, request)
		if err == nil {
			f.repo.Empty = false
		}
		return err
	}
	return seeder, f, source, destination, first, second
}

func TestRepositorySeedRejectsWrongProjectionIdentity(t *testing.T) {
	s, f, source, _, _, head := seedFixture(t)
	f.projectionLogin = "operator"
	if _, err := s.Plan(context.Background(), "source/widget", source, head); err == nil {
		t.Fatal("operator credential accepted as projection executor")
	}
	if f.mutations != 0 {
		t.Fatal("identity denial performed a mutation")
	}
}

func TestRepositorySeedRejectsRepositoryReplacementAtFinalReadback(t *testing.T) {
	s, f, source, _, _, head := seedFixture(t)
	ctx := context.Background()
	plan, err := s.Plan(ctx, "source/widget", source, head)
	if err != nil {
		t.Fatal(err)
	}
	push := s.push
	s.push = func(ctx context.Context, request PushRequest) error {
		err := push(ctx, request)
		f.repo.ID = 99
		return err
	}
	if _, err = s.Apply(ctx, "source/widget", source, head, plan.Fingerprint); err == nil {
		t.Fatal("replacement repository accepted as seed result")
	}
}

func TestRepositorySeedInitialRefUsesRealGitAndIsIdempotent(t *testing.T) {
	s, f, source, dest, _, head := seedFixture(t)
	ctx := context.Background()
	plan, err := s.Plan(ctx, "source/widget", source, head)
	if err != nil || plan.Action != "create_base_ref" || plan.Seeded {
		t.Fatalf("plan=%#v err=%v", plan, err)
	}
	push := s.push
	count := 0
	s.push = func(ctx context.Context, request PushRequest) error {
		count++
		if request.Refspec != head+":refs/heads/main" || request.ForceWithLeaseSHA != strings.Repeat("0", 40) {
			t.Fatalf("unsafe seed request %#v", request)
		}
		return push(ctx, request)
	}
	result, err := s.Apply(ctx, "source/widget", source, head, plan.Fingerprint)
	if err != nil || !result.Seeded || count != 1 {
		t.Fatalf("result=%#v err=%v pushes=%d", result, err, count)
	}
	if got := seedTestGit(t, "-C", dest, "rev-parse", "refs/heads/main"); got != head {
		t.Fatalf("provider=%s", got)
	}
	if got := seedTestGit(t, "-C", source, "rev-parse", "refs/heads/main"); got != head {
		t.Fatalf("source changed=%s", got)
	}
	if got := seedTestGit(t, "-C", dest, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main" {
		t.Fatalf("extra refs: %s", got)
	}
	if _, err = s.Apply(ctx, "source/widget", source, head, result.Fingerprint); err != nil || count != 1 {
		t.Fatalf("repeat err=%v pushes=%d", err, count)
	}
	if f.mutations != 0 {
		t.Fatal("seed performed provider REST mutation")
	}
}

func TestRepositorySeedEmptyLeaseRejectsConcurrentCreation(t *testing.T) {
	s, f, source, dest, first, head := seedFixture(t)
	ctx := context.Background()
	plan, err := s.Plan(ctx, "source/widget", source, head)
	if err != nil {
		t.Fatal(err)
	}
	push := s.push
	count := 0
	s.push = func(ctx context.Context, request PushRequest) error {
		count++
		seedTestGit(t, "-C", source, "push", dest, first+":refs/heads/main")
		f.repo.Empty = false
		return push(ctx, request)
	}
	if _, err = s.Apply(ctx, "source/widget", source, head, plan.Fingerprint); err == nil {
		t.Fatal("concurrent branch was overwritten")
	}
	if got := seedTestGit(t, "-C", dest, "rev-parse", "refs/heads/main"); got != first || count != 1 {
		t.Fatalf("provider=%s pushes=%d", got, count)
	}
}

func TestRepositorySeedReconcilesUnknownPushWithoutReplay(t *testing.T) {
	s, _, source, _, _, head := seedFixture(t)
	ctx := context.Background()
	plan, err := s.Plan(ctx, "source/widget", source, head)
	if err != nil {
		t.Fatal(err)
	}
	push := s.push
	count := 0
	s.push = func(ctx context.Context, request PushRequest) error {
		count++
		if err := push(ctx, request); err != nil {
			return err
		}
		return errors.New("response lost")
	}
	result, err := s.Apply(ctx, "source/widget", source, head, plan.Fingerprint)
	if err != nil || !result.Seeded || count != 1 {
		t.Fatalf("result=%#v err=%v pushes=%d", result, err, count)
	}
}

func TestRepositorySeedRefusesExistingDriftAndSourceMovement(t *testing.T) {
	s, f, source, dest, first, head := seedFixture(t)
	ctx := context.Background()
	plan, err := s.Plan(ctx, "source/widget", source, head)
	if err != nil {
		t.Fatal(err)
	}
	seedTestGit(t, "-C", source, "push", dest, first+":refs/heads/main")
	f.repo.Empty = false
	s.push = func(context.Context, PushRequest) error { t.Fatal("blocked seed pushed"); return nil }
	if _, err = s.Apply(ctx, "source/widget", source, head, plan.Fingerprint); err == nil {
		t.Fatal("stale provider plan accepted")
	}
	plan, err = s.Plan(ctx, "source/widget", source, head)
	if err != nil || plan.Action != "blocked" {
		t.Fatalf("drift plan=%#v err=%v", plan, err)
	}
	if _, err = s.Apply(ctx, "source/widget", source, head, plan.Fingerprint); err == nil {
		t.Fatal("existing provider drift overwritten")
	}
	seedTestGit(t, "-C", source, "update-ref", "refs/heads/main", first, head)
	if _, err = s.Plan(ctx, "source/widget", source, head); err == nil {
		t.Fatal("moved source accepted")
	}
}
