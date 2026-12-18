package config

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Xwudao/go-sqlcx/internal/manifest"
	"gopkg.in/yaml.v3"
)

func TestIncludeTablesRoundTrip(t *testing.T) {
	for input, want := range map[string][]string{
		"{}":                                  nil,
		"include_tables: []":                  {},
		"include_tables: [users, audit.logs]": {"users", "audit.logs"},
	} {
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(input), &node); err != nil {
			t.Fatal(err)
		}
		var opts manifest.Options
		if err := decodeOptions(&node, &opts); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var got manifest.Options
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.IncludeTables, want) {
			t.Errorf("%s via %s: got %#v, want %#v", input, data, got.IncludeTables, want)
		}
	}
}
