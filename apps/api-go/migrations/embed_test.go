package migrations

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The Node api's migrations, the source of these copies until the cutover (G9), when this test
// goes with apps/api.
var nodeDir = filepath.Join("..", "..", "api", "migrations")

func sqlNames(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	return names
}

func TestCopiesMatchNode(t *testing.T) {
	embedded := sqlNames(t, FS)
	node := sqlNames(t, os.DirFS(nodeDir))
	if len(node) == 0 {
		t.Fatalf("no migrations in %s", nodeDir)
	}

	if !slices.Equal(embedded, node) {
		t.Fatalf("embedded migrations %v differ from %s %v; run `go generate ./migrations`",
			embedded, nodeDir, node)
	}
	for _, name := range node {
		want, err := os.ReadFile(filepath.Join(nodeDir, name)) //nolint:gosec // G304: a migration of the repo
		if err != nil {
			t.Fatal(err)
		}
		got, err := FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the Node copy; run `go generate ./migrations` "+
				"(and never edit a committed migration)", name)
		}
	}
}
