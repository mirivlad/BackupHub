package backup

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// testPrimaryRepoTemplate is initialized once per test binary and copied into
// isolated service fixtures. Restic's password KDF makes repeated repository
// initialization needlessly slow, while repository initialization itself is
// covered directly by repository_init_test.go.
type testPrimaryRepoTemplate struct {
	stateDir string
	repoPath string
	key      []byte
}

var (
	primaryRepoTemplateOnce sync.Once
	primaryRepoTemplate     testPrimaryRepoTemplate
	primaryRepoTemplateErr  error
)

func getTestPrimaryRepoTemplate() (testPrimaryRepoTemplate, error) {
	primaryRepoTemplateOnce.Do(func() {
		stateDir, err := os.MkdirTemp("", "backuphub-test-primary-template-")
		if err != nil {
			primaryRepoTemplateErr = err
			return
		}
		primaryRepoTemplate.stateDir = stateDir
		repo, err := initRepository(context.Background(), stateDir, "")
		if err != nil {
			primaryRepoTemplateErr = err
			return
		}
		primaryRepoTemplate.repoPath = repo.path
		primaryRepoTemplate.key, err = os.ReadFile(repo.passwordFile)
		primaryRepoTemplateErr = err
	})
	return primaryRepoTemplate, primaryRepoTemplateErr
}

func TestMain(m *testing.M) {
	code := m.Run()
	if primaryRepoTemplate.stateDir != "" {
		_ = os.RemoveAll(primaryRepoTemplate.stateDir)
	}
	os.Exit(code)
}

func installTestPrimaryRepository(t *testing.T, stateDir string) {
	t.Helper()
	template, err := getTestPrimaryRepoTemplate()
	if err != nil {
		t.Fatal(err)
	}
	repoPath := filepath.Join(stateDir, "repository")
	if err := copyTestTree(template.repoPath, repoPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "restic.key"), template.key, 0600); err != nil {
		t.Fatal(err)
	}
}

func copyTestTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		from := filepath.Join(src, entry.Name())
		to := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			if err := copyTestTree(from, to); err != nil {
				return err
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		inErr := in.Close()
		outErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if inErr != nil {
			return inErr
		}
		if outErr != nil {
			return outErr
		}
	}
	return nil
}
