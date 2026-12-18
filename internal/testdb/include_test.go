package testdb

import (
	"bytes"
	"testing"

	"github.com/Xwudao/go-sqlcx/internal/codegen"
	"github.com/Xwudao/go-sqlcx/internal/config"
	"github.com/Xwudao/go-sqlcx/internal/linker"
)

func TestIncludeTablesKeepsQueryModels(t *testing.T) {
	targets, err := config.Load("sqlc.yaml", "")
	if err != nil {
		t.Fatal(err)
	}
	tg := targets[0]
	tg.Options.IncludeTables = []string{}
	for _, lazy := range []bool{false, true} {
		tg.Options.LazyTables = lazy
		f, err := linker.Link(tg)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Tables) != 0 || len(f.Views) == 0 {
			t.Fatalf("tables=%d views=%d", len(f.Tables), len(f.Views))
		}
		src, err := codegen.Generate(f)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(src, []byte("sqlcx.Select[db.User]")) || bytes.Contains(src, []byte("UsersTable")) ||
			bytes.Contains(src, []byte("func ListUsersByStatus()")) != lazy {
			t.Errorf("unexpected query or table output (lazy=%v)", lazy)
		}
		f.Views = nil
		empty, err := codegen.Generate(f)
		if err != nil || bytes.Contains(empty, []byte("import")) {
			t.Errorf("empty output: %s, %v", empty, err)
		}
	}
}
