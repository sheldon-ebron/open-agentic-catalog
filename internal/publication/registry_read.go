package publication

import (
	"context"
	"time"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

const (
	RegistryMaxPageSize   = 25
	RegistryPageByteLimit = 1 << 20
	// Leave room for the metadata, continuation and wrapper punctuation.
	RegistryPageEnvelopeBudget = 4096
)

func ValidRegistryName(name string) bool {
	return len(name) <= 200 && registryNamePattern.MatchString(name)
}
func ValidRegistryVersion(version string) bool { return registryVersionPattern.MatchString(version) }

type RegistryRead struct {
	Name, Version, Search, After string
	Limit                        int
	SnapshotID                   string
	ActivatedAt                  time.Time
}

type RegistryPage struct {
	SnapshotID  string
	ActivatedAt time.Time
	Members     []RegistryPublicDefinition
	More        bool
}

type RegistryPublicDefinition struct {
	Name       string
	Definition []byte
}

// ReadRegistry only reads an active generation for this manager's exact host.
func (m *RegistryManager) ReadRegistry(ctx context.Context, input RegistryRead) (RegistryPage, error) {
	if input.Limit < 1 || input.Limit > RegistryMaxPageSize || input.Name != "" && !ValidRegistryName(input.Name) || input.After != "" && !ValidRegistryName(input.After) || input.Version != "" && !ValidRegistryVersion(input.Version) {
		return RegistryPage{}, catalog.E(catalog.CodeInvalidArgument, "Registry read input is invalid")
	}
	return m.selections.ReadRegistryPage(ctx, m.tenant, m.host, input)
}
