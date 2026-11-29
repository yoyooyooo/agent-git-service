// Package onboardingtest provides an isolated native service and a real HTTP Git
// transport for repository-onboarding boundary tests. It never loads host config.
package onboardingtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/gitstore"
	"github.com/ngaut/agent-git-service/internal/integrations"
	"github.com/ngaut/agent-git-service/internal/service"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Fixture struct {
	Svc                               *service.Service
	Actor                             db.User
	Repo                              db.Repository
	Context                           context.Context
	ConfigPath, SourcePath, SourceSHA string
	Provider                          *Provider
}

type Provider struct {
	mu                                       sync.Mutex
	Server                                   *httptest.Server
	Root, Git                                string
	Exists, Grant, Protection, Hook, Actions bool
	Restricted                               bool
	Labels                                   map[string]bool
	Writes, Creates, Pushes                  int
	UnknownCreate                            bool
}

func New(t testing.TB, existing bool) *Fixture {
	t.Helper()
	root := t.TempDir()
	database, err := gorm.Open(sqlite.Open(filepath.Join(root, "native.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err = database.AutoMigrate(&db.User{}, &db.Repository{}, &db.Collaborator{}, &db.TeamMember{}, &db.TeamRepository{}, &db.OrganizationMember{}); err != nil {
		t.Fatal(err)
	}
	actor := db.User{Login: "source", Type: db.TypeUser, UserKind: db.UserKindHuman, SiteAdmin: true}
	if err = database.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	repo := db.Repository{OwnerID: actor.ID, Name: "widget", FullName: "source/widget", DefaultBranch: "main", Private: true}
	if err = database.Create(&repo).Error; err != nil {
		t.Fatal(err)
	}
	native, err := gitstore.New(filepath.Join(root, "native"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := service.ContextWithUser(context.Background(), actor)
	if err = native.Init(ctx, repo.FullName, "main", true); err != nil {
		t.Fatal(err)
	}
	source, err := native.GetRepoPath(ctx, repo.FullName)
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f := &Fixture{Actor: actor, Repo: repo, Context: ctx, SourcePath: source, ConfigPath: filepath.Join(root, "integrations.yaml")}
	f.SourceSHA = Git(t, git, "-C", source, "rev-parse", "refs/heads/main")
	p := &Provider{Root: filepath.Join(root, "provider"), Git: git, Labels: map[string]bool{}, Exists: existing, Grant: existing, Protection: existing, Hook: existing, Actions: existing, Restricted: existing}
	f.Provider = p
	if existing {
		p.init(t)
		Git(t, git, "-C", source, "push", p.path(), "refs/heads/main:refs/heads/main")
		for _, label := range []string{forgejointegration.AGSActionRebaseLabel, forgejointegration.AGSStatusRebasingLabel, forgejointegration.AGSStatusProjectionDriftLabel, forgejointegration.AGSStatusRebaseConflictLabel, forgejointegration.AGSStatusBlockedLabel, forgejointegration.AGSStatusNeedsRebaseLabel} {
			p.Labels[label] = true
		}
	}
	p.Server = httptest.NewServer(p.handler(t))
	t.Cleanup(p.Server.Close)
	projectionToken := filepath.Join(root, "projection.token")
	operatorToken := filepath.Join(root, "operator.token")
	hookSecret := filepath.Join(root, "hook.secret")
	for path, data := range map[string]string{projectionToken: "fixture-projection-token", operatorToken: "fixture-operator-token", hookSecret: "fixture-hook-secret"} {
		if err = os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mapping, binding := "{}", "{}"
	if existing {
		mapping = "\n    source/widget:\n      owner: team\n      repo: widget\n      base_branch: main\n      auto_pr: true"
		binding = "\n    source/widget:\n      backend: forgejo\n      repository: team/widget\n      required_checks: []"
	}
	raw := fmt.Sprintf(`# preserved operator comment
forgejo:
  enabled: true
  explicit_repositories_only: true
  repository_onboarding_enabled: true
  base_url: %s
  token_file: %s
  webhook_secret_file: %s
  default_owner: team
  private_repos: true
  auto_pr: true
  authority_policy:
    enabled: true
    webhook_url: https://native.example.test/hooks/forgejo
    integration_bot: ags-bot
    operator_token_file: %s
  repos: %s
ci:
  default_backend: forgejo
  backends:
    forgejo:
      kind: forgejo
      url: %s
      token_file: %s
      allow_http: true
  repositories: %s
outbound:
  targets:
    drift:
      enabled: true
      type: feishu_webhook
      webhook_url: https://hooks.example.test/drift
  events:
    projection_drift:
      enabled: true
      targets: [drift]
`, p.Server.URL, projectionToken, hookSecret, operatorToken, mapping, p.Server.URL, projectionToken, binding)
	if err = os.WriteFile(f.ConfigPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	f.Svc = &service.Service{DB: database, Git: native}
	f.Reload(t)
	return f
}

func (f *Fixture) Reload(t testing.TB) {
	t.Helper()
	store, err := integrations.NewRepositoryStore(f.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Snapshot().Config
	projection, err := forgejointegration.LoadTokenFile(cfg.Forgejo.ToForgejoIntegrationConfig())
	if err != nil {
		t.Fatal(err)
	}
	projection, err = forgejointegration.LoadWebhookSecretFile(projection)
	if err != nil {
		t.Fatal(err)
	}
	fi := forgejointegration.New(projection, forgejointegration.NewHTTPClient(projection.BaseURL, projection.Token), nil)
	ci, err := cibackend.New(cfg.CI, filepath.Dir(f.ConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	fi.SetRepositoryMapReader(store.ForgejoMappings)
	ci.SetRepositoryBindingsReader(store.CIBindings)
	f.Svc.RepositoryConfiguration = store
	f.Svc.ForgejoIntegration = fi
	f.Svc.CI = ci
}

func (f *Fixture) Request() service.RepositoryOnboardingRequest {
	checks := []string{}
	ack := true
	return service.RepositoryOnboardingRequest{MergeMethod: "fast-forward-only", FastForwardAck: &ack, RequiredChecks: &checks}
}

func (p *Provider) Counts() (writes, creates, pushes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Writes, p.Creates, p.Pushes
}
func (p *Provider) path() string { return filepath.Join(p.Root, "team", "widget.git") }
func (p *Provider) init(t testing.TB) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p.path()), 0700); err != nil {
		t.Fatal(err)
	}
	Git(t, p.Git, "init", "--bare", "--initial-branch=main", p.path())
	Git(t, p.Git, "-C", p.path(), "config", "http.receivepack", "true")
}

func Git(t testing.TB, git string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated git failed: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *Provider) handler(t testing.TB) http.HandlerFunc {
	gitHTTP := &cgi.Handler{Path: p.Git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + p.Root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=ags-bot", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}}
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/team/widget.git/") {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
				p.mu.Lock()
				p.Pushes++
				p.mu.Unlock()
			}
			gitHTTP.ServeHTTP(w, r)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		const prefix = "/api/v1/repos/team/widget"
		if r.Method == "GET" {
			switch r.URL.Path {
			case prefix:
				if !p.Exists {
					w.WriteHeader(404)
					return
				}
				cmd := exec.Command(p.Git, "-C", p.path(), "rev-parse", "--verify", "refs/heads/main")
				empty := cmd.Run() != nil
				_ = json.NewEncoder(w).Encode(forgejointegration.RepositoryOnboardingState{ID: 42, FullName: "team/widget", Private: true, DefaultBranch: "main", Empty: empty, HasActions: &p.Actions})
			case "/api/v1/orgs/team":
				w.WriteHeader(404)
			case "/api/v1/user":
				login := "operator"
				if r.Header.Get("Authorization") == "token fixture-projection-token" {
					login = "ags-bot"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 13, "login": login, "is_admin": true})
			case "/api/v1/users/team":
				_ = json.NewEncoder(w).Encode(map[string]any{"login": "team"})
			case prefix + "/collaborators/ags-bot/permission":
				if !p.Grant {
					w.WriteHeader(404)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"permission": "write"})
			case prefix + "/branch_protections/main":
				if !p.Protection {
					w.WriteHeader(404)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"enable_push": true, "enable_force_push": false, "enable_push_whitelist": p.Restricted, "push_whitelist_usernames": []string{"ags-bot"}})
			case prefix + "/labels":
				labels := []map[string]string{}
				for name := range p.Labels {
					labels = append(labels, map[string]string{"name": name})
				}
				_ = json.NewEncoder(w).Encode(labels)
			case prefix + "/hooks":
				hooks := []map[string]any{}
				if p.Hook {
					hooks = append(hooks, map[string]any{"id": 9, "active": true, "events": []string{"pull_request", "issues", "delete"}, "config": map[string]string{"url": "https://native.example.test/hooks/forgejo"}})
				}
				_ = json.NewEncoder(w).Encode(hooks)
			default:
				t.Errorf("unexpected provider GET %s", r.URL.Path)
				w.WriteHeader(404)
			}
			return
		}
		p.Writes++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/admin/users/team/repos":
			p.Creates++
			p.Exists = true
			p.init(t)
			if p.UnknownCreate {
				w.WriteHeader(500)
			} else {
				w.WriteHeader(201)
			}
		case "PUT " + prefix + "/collaborators/ags-bot":
			p.Grant = true
		case "PATCH " + prefix:
			p.Actions = true
		case "POST " + prefix + "/branch_protections":
			p.Protection = true
		case "PATCH " + prefix + "/branch_protections/main":
			if len(body) != 1 || body["enable_force_push"] != false {
				t.Error("existing branch restrictions were rewritten")
			}
		case "POST " + prefix + "/labels":
			name, _ := body["name"].(string)
			p.Labels[name] = true
		case "POST " + prefix + "/hooks":
			p.Hook = true
		default:
			t.Errorf("unexpected provider mutation %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}
}
