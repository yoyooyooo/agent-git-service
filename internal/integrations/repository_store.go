package integrations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"gopkg.in/yaml.v3"
)

var ErrRepositoryConfigurationChanged = errors.New("repository configuration changed")

// RepositoryConfiguration is immutable once published. The existing integrations
// YAML is the only durable authority; this object is its in-process read view.
type RepositoryConfiguration struct {
	Config   Config
	Mappings map[string]forgejointegration.RepoMapping
	raw      []byte
}

// RepositoryStore changes only repository mappings and CI bindings. Runtime
// consumers obtain both from one atomic snapshot, never from a second database.
type RepositoryStore struct {
	path     string
	current  atomic.Pointer[RepositoryConfiguration]
	mutation chan struct{}
}

func NewRepositoryStore(path string) (*RepositoryStore, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(path)
	if err != nil || !repositoryConfigurationFile(st) {
		return nil, fmt.Errorf("repository onboarding requires an owner-only regular integrations file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := parseFile(raw)
	if err != nil {
		return nil, err
	}
	if !cfg.Forgejo.Enabled || !cfg.Forgejo.ExplicitRepositoriesOnly || !cfg.Forgejo.RepositoryOnboardingEnabled {
		return nil, fmt.Errorf("repository onboarding requires an enabled explicit-only Forgejo configuration")
	}
	if !cfg.Forgejo.AuthorityPolicy.Enabled || strings.TrimSpace(cfg.Forgejo.AuthorityPolicy.WebhookURL) == "" || strings.TrimSpace(cfg.Forgejo.AuthorityPolicy.IntegrationBot) == "" {
		return nil, fmt.Errorf("repository onboarding requires explicit authority policy, webhook URL and integration bot")
	}
	_, targets, enabled, err := cfg.ResolveOutboundEventTargets(OutboundEventProjectionDrift)
	if err != nil || !enabled || len(targets) == 0 {
		return nil, fmt.Errorf("repository onboarding requires a projection drift alert target")
	}
	s := &RepositoryStore{path: path, mutation: make(chan struct{}, 1)}
	s.current.Store(repositorySnapshot(cfg, raw))
	return s, nil
}

func repositorySnapshot(cfg Config, raw []byte) *RepositoryConfiguration {
	return &RepositoryConfiguration{Config: cfg, Mappings: cfg.Forgejo.ToForgejoIntegrationConfig().RepoMap, raw: raw}
}

func (s *RepositoryStore) Snapshot() *RepositoryConfiguration { return s.current.Load() }
func (s *RepositoryStore) ForgejoMappings() map[string]forgejointegration.RepoMapping {
	return s.Snapshot().Mappings
}
func (s *RepositoryStore) CIBindings() map[string]cibackend.Binding {
	return s.Snapshot().Config.CI.Repositories
}

// Check refuses to overwrite an independently edited file or a stale in-memory
// configuration. Secret-bearing bytes are compared privately, never hashed into
// a plan fingerprint or returned in an API receipt.
func (s *RepositoryStore) Check(expected *RepositoryConfiguration) error {
	if expected != s.Snapshot() {
		return ErrRepositoryConfigurationChanged
	}
	st, err := os.Lstat(s.path)
	if err != nil || !repositoryConfigurationFile(st) {
		return ErrRepositoryConfigurationChanged
	}
	raw, err := os.ReadFile(s.path)
	if err != nil || !bytes.Equal(raw, expected.raw) {
		return ErrRepositoryConfigurationChanged
	}
	return nil
}

func repositoryConfigurationFile(st os.FileInfo) bool {
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 4<<20 {
		return false
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == uint32(os.Geteuid())
}

// Begin serializes bounded administrator applies within and across processes.
// Uncoordinated manual file writers must stop the service before editing; Check
// detects an already changed file but cannot fence a writer that ignores locks.
func (s *RepositoryStore) Begin(ctx context.Context) (*RepositoryConfiguration, func(), error) {
	select {
	case s.mutation <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	lock, err := os.OpenFile(s.path+".onboarding.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		<-s.mutation
		return nil, nil, fmt.Errorf("repository configuration lock unavailable")
	}
	st, err := lock.Stat()
	if err != nil || !repositoryConfigurationFile(st) {
		_ = lock.Close()
		<-s.mutation
		return nil, nil, fmt.Errorf("repository configuration lock must be owner-only")
	}
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			_ = lock.Close()
			<-s.mutation
			return nil, nil, fmt.Errorf("repository configuration lock failed")
		}
		select {
		case <-ctx.Done():
			_ = lock.Close()
			<-s.mutation
			return nil, nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	release := func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); _ = lock.Close(); <-s.mutation }
	current := s.Snapshot()
	if err := s.Check(current); err != nil {
		release()
		return nil, nil, err
	}
	return current, release, nil
}

// Commit preserves all other YAML nodes, including comments and secret file
// references. It validates before rename and publishes both runtime maps in one
// atomic operation after the durable file is written. Reapplying is a no-op.
func (s *RepositoryStore) Commit(expected *RepositoryConfiguration, repository string, mapping ForgejoRepoConfig, binding cibackend.Binding) error {
	if err := s.Check(expected); err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(expected.raw, &document); err != nil {
		return err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("invalid integrations document")
	}
	root := document.Content[0]
	for _, edit := range []struct {
		section, key string
		value        any
	}{{"forgejo", "repos", mapping}, {"ci", "repositories", binding}} {
		section, err := repositoryYAMLMapping(root, edit.section)
		if err != nil {
			return err
		}
		repos, err := repositoryYAMLMapping(section, edit.key)
		if err != nil {
			return err
		}
		var value yaml.Node
		if err := value.Encode(edit.value); err != nil {
			return err
		}
		repositoryYAMLSet(repos, repository, &value)
	}
	raw, err := yaml.Marshal(&document)
	if err != nil {
		return err
	}
	cfg, err := parseFile(raw)
	if err != nil {
		return err
	}
	// Semantic equality avoids rewriting formatting on a converged apply.
	var original map[string]any
	var next map[string]any
	if err := yaml.Unmarshal(expected.raw, &original); err != nil {
		return err
	}
	if err := yaml.Unmarshal(raw, &next); err != nil {
		return err
	}
	a, _ := yaml.Marshal(original)
	b, _ := yaml.Marshal(next)
	if bytes.Equal(a, b) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".repository-onboarding-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = s.Check(expected); err != nil {
		return err
	}
	if err = os.Rename(name, s.path); err != nil {
		return err
	}
	// Rename is the commit point. Publish even if a subsequent directory sync
	// cannot be attested, so the service never keeps serving the previous maps.
	s.current.Store(repositorySnapshot(cfg, raw))
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func repositoryYAMLMapping(parent *yaml.Node, key string) (*yaml.Node, error) {
	for i := 0; i < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			v := parent.Content[i+1]
			if v.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("configuration section %s must be a mapping", key)
			}
			return v, nil
		}
	}
	v := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	repositoryYAMLSet(parent, key, v)
	return v, nil
}
func repositoryYAMLSet(parent *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1] = value
			return
		}
	}
	parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}
