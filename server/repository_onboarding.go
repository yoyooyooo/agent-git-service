package server

import (
	"fmt"

	"github.com/ngaut/agent-git-service/config"
	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/integrations"
)

func initRepositoryConfiguration(cfg config.Config) (*integrations.RepositoryStore, error) {
	if cfg.IntegrationsConfigFile == "" {
		return nil, nil
	}
	file, err := integrations.LoadFile(cfg.IntegrationsConfigFile)
	if err != nil {
		return nil, err
	}
	if !file.Forgejo.RepositoryOnboardingEnabled {
		return nil, nil
	}
	return integrations.NewRepositoryStore(cfg.IntegrationsConfigFile)
}

func bindRepositoryConfiguration(store *integrations.RepositoryStore, forgejo *forgejointegration.Integration, ci *cibackend.Registry) error {
	if store == nil {
		return nil
	}
	if forgejo == nil || ci == nil {
		return fmt.Errorf("Forgejo and CI adapters are required")
	}
	// The store is captured before adapter construction. Refuse a file edited
	// during startup rather than combine old credentials/backend options with
	// mappings and CI bindings from a newer file generation.
	if err := store.Check(store.Snapshot()); err != nil {
		return err
	}
	forgejo.SetRepositoryMapReader(store.ForgejoMappings)
	ci.SetRepositoryBindingsReader(store.CIBindings)
	return nil
}
