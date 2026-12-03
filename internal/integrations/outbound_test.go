package integrations

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOutboundConfigResolveEventTargets(t *testing.T) {
	cfg := Config{
		Outbound: OutboundConfig{
			Targets: map[string]OutboundTargetConfig{
				"department_official": {
					Type:           OutboundTargetTypeFeishuWebhook,
					Enabled:        true,
					Name:           "部门正式群",
					WebhookURLFile: "/run/secrets/feishu-webhook",
				},
			},
			Events: map[string]OutboundEventConfig{
				OutboundEventPullRequestMerged: {Enabled: true, Targets: []string{"department_official"}},
			},
		},
	}

	event, targets, ok, err := cfg.ResolveOutboundEventTargets(OutboundEventPullRequestMerged)
	if err != nil {
		t.Fatalf("ResolveOutboundEventTargets: %v", err)
	}
	if !ok || !event.Enabled || len(targets) != 1 || targets[0].ID != "department_official" || targets[0].Target.Name != "部门正式群" {
		t.Fatalf("unexpected outbound resolution: ok=%v event=%#v targets=%#v", ok, event, targets)
	}
}

func TestOutboundConfigFallsBackToLegacyNotifications(t *testing.T) {
	cfg := Config{
		Notifications: NotificationsConfig{
			Targets: map[string]NotificationTargetConfig{
				"department_official": {
					Type:           NotificationTargetTypeFeishuWebhook,
					Enabled:        true,
					Name:           "部门正式群",
					WebhookURLFile: "/run/secrets/feishu-webhook",
				},
			},
			Events: map[string]NotificationEventConfig{
				NotificationEventPullRequestMerged: {Enabled: true, Targets: []string{"department_official"}},
			},
		},
	}

	_, targets, ok, err := cfg.ResolveOutboundEventTargets(OutboundEventPullRequestMerged)
	if err != nil {
		t.Fatalf("ResolveOutboundEventTargets legacy fallback: %v", err)
	}
	if !ok || len(targets) != 1 || targets[0].ID != "department_official" || targets[0].Target.Type != OutboundTargetTypeFeishuWebhook {
		t.Fatalf("unexpected legacy fallback: ok=%v targets=%#v", ok, targets)
	}
}

func TestOutboundConfigReposAllowlistPreservesRepositoryOnboardingReadiness(t *testing.T) {
	dir := t.TempDir()
	webhookPath := filepath.Join(dir, "feishu-webhook.txt")
	if err := os.WriteFile(webhookPath, []byte("https://open.feishu.example.test/hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "integrations.yaml")
	raw := `forgejo:
  enabled: true
  explicit_repositories_only: true
  repository_onboarding_enabled: true
  base_url: https://forgejo.example.test
  authority_policy:
    enabled: true
    webhook_url: https://ags.example.test/api/v3/webhooks/forgejo
    integration_bot: ags-forgejo-bot
outbound:
  targets:
    frontend_alerts:
      type: feishu_webhook
      enabled: true
      name: Frontend Alerts
      webhook_url_file: ` + webhookPath + `
  events:
    projection_drift:
      enabled: true
      targets: [frontend_alerts]
      repos:
        - "UX/*"
        - "platform-team/core-web"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	event, targets, ok, err := cfg.ResolveOutboundEventTargets(OutboundEventProjectionDrift)
	if err != nil {
		t.Fatalf("ResolveOutboundEventTargets: %v", err)
	}
	if !ok || !event.Enabled || len(targets) != 1 {
		t.Fatalf("expected enabled target resolution: ok=%v event=%#v targets=%#v", ok, event, targets)
	}
	if len(event.Repos) != 2 || event.Repos[0] != "ux/*" || event.Repos[1] != "platform-team/core-web" {
		t.Fatalf("unexpected normalized repos: %#v", event.Repos)
	}
	if !MatchOutboundRepoPatterns(event.Repos, "ux/shipping-portal") || !MatchOutboundRepoPatterns(event.Repos, "Platform-Team/Core-Web") {
		t.Fatalf("expected allowlist to admit matching repos: %#v", event.Repos)
	}
	if MatchOutboundRepoPatterns(event.Repos, "other-owner/agent-kit") || MatchOutboundRepoPatterns(event.Repos, "ux-extra/repo") {
		t.Fatalf("expected allowlist to reject non-matching repos: %#v", event.Repos)
	}
	if _, err := NewRepositoryStore(cfgPath); err != nil {
		t.Fatalf("NewRepositoryStore with repos allowlist should succeed: %v", err)
	}

	for _, bad := range []string{"", "no-slash", "owner/", "/repo", "a/b/c", "../ux/*", "ux/[bad"} {
		if _, err := NormalizeOutboundRepoPatterns("outbound.events.projection_drift.repos", []string{bad}); err == nil {
			t.Fatalf("expected invalid repo pattern %q to fail validation", bad)
		}
	}
}
