//go:build functional

package database

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
)

// compareMigrationFiles walks the checkout independently of go:embed. Match
// both names and bytes to what the actual core and optional loaders consumed.
func compareMigrationFiles(source fs.FS, loaded map[string]string) error {
	seen := make(map[string]bool)
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path.Ext(name) != ".sql" {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("migration %s must be a regular file", name)
		}
		want, ok := loaded[name]
		if !ok {
			return fmt.Errorf("migration %s absent from core and semantic loaders", name)
		}
		raw, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(raw)) != want {
			return fmt.Errorf("loaded checksum differs for migration %s", name)
		}
		seen[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	for name := range loaded {
		if !seen[name] {
			return fmt.Errorf("loaded migration %s missing from source", name)
		}
	}
	return nil
}

func TestMigrationSourceInventory(t *testing.T) {
	tx := &identityScriptedTx{fakeCommandTx: &fakeCommandTx{}, queryRows: []pgx.Row{
		scannerFunc(func(dest ...any) error { setScanDestination(t, dest, 0, false); return nil }),
	}}
	plan, err := planMigrations(t.Context(), tx)
	if err != nil {
		t.Fatal(err)
	}
	_, optionalChecksum, err := semanticSchemaInput()
	if err != nil {
		t.Fatal(err)
	}
	loaded := map[string]string{fmt.Sprintf("semantic/%06d.sql", semanticSchemaVersion): optionalChecksum}
	for _, migration := range plan {
		loaded[migration.Name] = migration.Checksum
	}
	if err := compareMigrationFiles(os.DirFS(filepath.Join("..", "..", "..", "migrations")), loaded); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationSourceInventoryRejectsUnconsumedSQL(t *testing.T) {
	sql := []byte("SELECT 1;")
	for _, unknown := range []string{"pending/000002_next.sql", "semantic/000002.sql"} {
		files := fstest.MapFS{"000001_base.sql": &fstest.MapFile{Data: sql}, unknown: &fstest.MapFile{Data: sql}}
		loaded := map[string]string{"000001_base.sql": fmt.Sprintf("%x", sha256.Sum256(sql))}
		if err := compareMigrationFiles(files, loaded); err == nil || !strings.Contains(err.Error(), unknown) {
			t.Errorf("expected the unconsumed migration name %q, got %v", unknown, err)
		}
	}
}
