package linker

import (
	"slices"
	"strings"
	"testing"

	"github.com/Xwudao/go-sqlcx/internal/manifest"
)

func TestSelectTables(t *testing.T) {
	schemas := []manifest.Schema{
		{Name: "public", Tables: []manifest.Table{{Schema: "public", Name: "users"}, {Schema: "public", Name: "orders"}}},
		{Name: "audit", Tables: []manifest.Table{{Schema: "audit", Name: "users"}}},
	}
	for _, tc := range []struct {
		include, skip, want []string
	}{
		{nil, nil, []string{"public.users", "public.orders", "audit.users"}},
		{[]string{}, nil, nil},
		{[]string{"audit.users"}, nil, []string{"audit.users"}},
		{[]string{"orders", "users", "public.users", "users"}, []string{"audit.users"}, []string{"public.users", "public.orders"}},
		{[]string{"public.users"}, []string{"users"}, nil},
	} {
		tables, err := selectTables(schemas, manifest.Options{IncludeTables: tc.include, SkipTables: tc.skip})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tb := range tables {
			got = append(got, tb.Schema+"."+tb.Name)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("include %#v skip %v: got %v want %v", tc.include, tc.skip, got, tc.want)
		}
	}
	for _, name := range []string{"missing", "audit.orders"} {
		_, err := selectTables(schemas, manifest.Options{IncludeTables: []string{"users", name}, SkipTables: []string{name}})
		if err == nil || !strings.Contains(err.Error(), "include_tables") || !strings.Contains(err.Error(), name) {
			t.Errorf("unknown %q: %v", name, err)
		}
	}
}
