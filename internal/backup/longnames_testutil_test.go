package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mirivlad/BackupHub/internal/catalog"
	"github.com/mirivlad/BackupHub/internal/vault"
)

// fastServiceFixture builds an isolated service backed by a passwordless
// repository. Passwordless Restic avoids the scrypt KDF cost of the legacy
// password-protected primary repository, keeping the long-name regression
// tests fast in CI while exercising the same production paths.
func fastServiceFixture(t *testing.T) (*Service, *repository, string) {
	t.Helper()
	state := privateDir(t)
	c, err := catalog.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err = vault.Initialize(c); err != nil {
		t.Fatal(err)
	}
	v, err := vault.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	svc := newFastServiceWithCatalog(t, c, v)
	disk := privateDir(t)
	storage, err := svc.registerStorage(context.Background(), "Fast long-name repository", filepath.Join(disk, "repository"), "", NoPasswordMode)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := svc.repositoryFor(context.Background(), storage.ID)
	if err != nil {
		t.Fatal(err)
	}
	return svc, repo, storage.ID
}

func newFastServiceWithCatalog(t *testing.T, c *catalog.Catalog, v *vault.Vault) *Service {
	t.Helper()
	stage := filepath.Join(c.DataDir, "staging")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	return &Service{
		catalog: c, vault: v,
		repo:     &repository{path: filepath.Join(c.DataDir, "primary-uninitialized"), passwordFile: filepath.Join(c.DataDir, "unused.key"), passwordMode: PasswordMode},
		stageDir: stage,
		wake:     make(chan struct{}, 1), verificationWake: make(chan struct{}, 1), retentionWake: make(chan struct{}, 1), stopped: make(chan struct{}),
	}
}
