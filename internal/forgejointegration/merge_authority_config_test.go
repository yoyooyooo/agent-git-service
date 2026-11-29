package forgejointegration

import "testing"

func TestMergeAuthorityConfigurationRespectsExplicitProjectionPolicy(t *testing.T) {
	const repository = "source/project"
	enabled, disabled := true, false
	for _, tc := range []struct {
		name string
		cfg  Config
		deny bool
	}{
		{"integration disabled", Config{}, false},
		{"implicit projection", Config{Enabled: true, AutoPullRequest: true}, true},
		{"unmapped owner", Config{Enabled: true, AutoPullRequest: true, DefaultOwner: "another"}, true},
		{"mirror only", Config{Enabled: true, DefaultOwner: "another"}, false},
		{"repository disabled", Config{Enabled: true, AutoPullRequest: true, RepoMap: map[string]RepoMapping{repository: {Enabled: &disabled}}}, false},
		{"PR projection disabled", Config{Enabled: true, AutoPullRequest: true, RepoMap: map[string]RepoMapping{repository: {AutoPR: &disabled}}}, false},
		{"PR projection enabled by override", Config{Enabled: true, RepoMap: map[string]RepoMapping{repository: {AutoPR: &enabled}}}, true},
		{"explicit merge authority", Config{Enabled: true, AutoPullRequest: true, RepoMap: map[string]RepoMapping{repository: {DelegatedMergeMethod: "fast-forward-only"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			integration := New(tc.cfg, &fakeClient{}, nil)
			if err := integration.ValidateMergeAuthorityConfiguration(repository); (err != nil) != tc.deny {
				t.Fatalf("deny=%t err=%v", tc.deny, err)
			}
		})
	}
	var integration *Integration
	if err := integration.ValidateMergeAuthorityConfiguration(repository); err != nil {
		t.Fatalf("absent integration requires no provider: %v", err)
	}
}
