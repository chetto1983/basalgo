package modules

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"
)

const root = "github.com/chetto1983/basalgo/internal/"

// A module that imports another can no longer be removed, tested or moved to its own service
// alone. What it needs from another module is an interface, filled in modules.go.
func TestBoundaries(t *testing.T) {
	checked := 0
	err := fs.WalkDir(os.DirFS(".."), ".", func(file string, _ fs.DirEntry, err error) error {
		if err != nil || path.Ext(file) != ".go" {
			return err
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), "../"+file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, spec := range parsed.Imports {
			imported, internal := strings.CutPrefix(strings.Trim(spec.Path.Value, `"`), root)
			if internal && !allowed(path.Dir(file), imported) {
				t.Errorf("%s must not import %s", file, imported)
			}
		}
		return nil
	})
	if err != nil || checked < 10 {
		t.Fatalf("checked %d files: %v", checked, err)
	}
}

func allowed(from, imported string) bool {
	target, isModule := strings.CutPrefix(imported, "modules/")
	if !isModule {
		return imported != "modules" || from == "app" || from == "modules"
	}
	source, _ := strings.CutPrefix(from, "modules/")
	return from == "modules" || strings.Split(source, "/")[0] == strings.Split(target, "/")[0]
}

func TestAllowed(t *testing.T) {
	for _, tc := range []struct {
		from, imported string
		want           bool
	}{
		{"modules/a", "db", true},
		{"modules/a", "modules/a/store", true},
		{"modules/a", "modules/b", false},
		{"modules/a/store", "modules/b", false},
		{"modules/a", "modules", false},
		{"modules", "modules/a", true},
		{"app", "modules", true},
		{"app", "modules/a", false},
		{"db", "modules/a", false},
	} {
		if got := allowed(tc.from, tc.imported); got != tc.want {
			t.Errorf("allowed(%s, %s) = %t", tc.from, tc.imported, got)
		}
	}
}
