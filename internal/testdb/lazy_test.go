package testdb

import (
	"go/types"
	"path/filepath"
	"regexp"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/Xwudao/go-sqlcx/internal/codegen"
	"github.com/Xwudao/go-sqlcx/internal/config"
	"github.com/Xwudao/go-sqlcx/internal/linker"
)

// TestLazyTables generates the test project with lazy_tables and type-checks
// the result in place of the committed dynamic package: every table and
// query view must become an accessor function, and no descriptor may be
// built by a package-level variable (which would keep it alive in every
// binary).
func TestLazyTables(t *testing.T) {
	targets, err := config.Load("sqlc.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	tg := targets[0]
	tg.Options.LazyTables = true
	f, err := linker.Link(tg)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Tables) == 0 || len(f.Views) == 0 {
		t.Fatal("the test project should have tables and query views")
	}
	src, err := codegen.Generate(f)
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`(?m)^var \w+ = .*\(`).Find(src); m != nil {
		t.Fatalf("lazy output still initialises a descriptor at package level: %s", m)
	}

	genPath, err := filepath.Abs(filepath.Join(tg.OutDir, "sqlcx_gen.go"))
	if err != nil {
		t.Fatal(err)
	}
	pkgs, err := packages.Load(&packages.Config{
		Mode:    packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax,
		Dir:     tg.OutDir,
		Overlay: map[string][]byte{genPath: src},
	}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatal("lazy output does not type-check")
	}
	scope := pkgs[0].Types.Scope()
	var names []string
	for _, tb := range f.Tables {
		names = append(names, tb.VarName)
	}
	for _, v := range f.Views {
		names = append(names, v.VarName)
	}
	for _, name := range names {
		fn, ok := scope.Lookup(name).(*types.Func)
		if !ok {
			t.Errorf("%s is %v, want an accessor function", name, scope.Lookup(name))
			continue
		}
		sig := fn.Type().(*types.Signature)
		if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
			t.Errorf("%s has signature %s", name, sig)
		}
	}
}
