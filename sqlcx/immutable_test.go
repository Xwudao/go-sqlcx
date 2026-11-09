package sqlcx_test

import (
	"strings"
	"testing"

	"github.com/Xwudao/go-sqlcx/internal/testdb/db"
	"github.com/Xwudao/go-sqlcx/internal/testdb/dynamic"
	"github.com/Xwudao/go-sqlcx/sqlcx"
)

// render returns the SQL or the build error text of b.
func render(t *testing.T, b builder) string {
	t.Helper()
	sql, _, err := b.Build()
	if err != nil {
		return "error: " + err.Error()
	}
	return sql
}

// TestBuildersAreImmutable branches every builder from a shared base,
// including into failing branches, and checks that neither the base nor the
// sibling branch observes the other's clauses or errors.
func TestBuildersAreImmutable(t *testing.T) {
	u := dynamic.Users
	cases := []struct {
		name         string
		base         func() builder
		left, right  func(builder) builder
		wantLeftSub  string
		wantRightSub string
	}{
		{
			name: "select",
			base: func() builder { return u.Query().Where(u.Age.Gt(18)) },
			left: func(b builder) builder {
				return b.(sqlcx.Select[db.User]).OrderBy(u.ID.Asc()).Limit(5)
			},
			right: func(b builder) builder {
				return b.(sqlcx.Select[db.User]).Limit(-1)
			},
			wantLeftSub:  "ORDER BY",
			wantRightSub: "negative LIMIT",
		},
		{
			name: "update",
			base: func() builder { return u.Update().Set(u.Name, "a").Where(u.ID.Eq(1)) },
			left: func(b builder) builder {
				return b.(sqlcx.Update[db.User]).Set(u.Age, 3)
			},
			right: func(b builder) builder {
				return b.(sqlcx.Update[db.User]).Set(u.Name, "dup")
			},
			wantLeftSub:  `"age" = $`,
			wantRightSub: "assigned more than once",
		},
		{
			name: "delete",
			base: func() builder { return u.Delete().Where(u.ID.Eq(1)) },
			left: func(b builder) builder {
				return b.(sqlcx.Delete[db.User]).Where(u.Age.Lt(3))
			},
			right: func(b builder) builder {
				return b.(sqlcx.Delete[db.User]).Where(u.Name.Eq("x"))
			},
			wantLeftSub:  `"age" < $`,
			wantRightSub: `"name" = $`,
		},
		{
			name: "insert",
			base: func() builder { return u.Insert().Set(u.Email, "e").Set(u.Name, "n") },
			left: func(b builder) builder {
				return b.(sqlcx.Insert[db.User]).OnConflict(u.Email).DoUpdateExcluded(u.Name)
			},
			right: func(b builder) builder {
				return b.(sqlcx.Insert[db.User]).Set(u.Email, "again")
			},
			wantLeftSub:  `DO UPDATE SET "name" = EXCLUDED."name"`,
			wantRightSub: "inserted more than once",
		},
		{
			name: "conflict",
			base: func() builder {
				return u.Insert().Set(u.Email, "e").OnConflict(u.Email).DoUpdateExcluded(u.Name)
			},
			left: func(b builder) builder {
				return b.(sqlcx.Upsert[db.User]).Where(u.Age.Gt(1))
			},
			right: func(b builder) builder {
				return b.(sqlcx.Upsert[db.User]).OnConflictDoNothing()
			},
			wantLeftSub:  `WHERE "users"."age" > $`,
			wantRightSub: "DO NOTHING",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.base()
			before := render(t, base)
			left := render(t, tc.left(base))
			right := render(t, tc.right(base))
			if after := render(t, base); after != before {
				t.Fatalf("base changed:\nbefore %s\nafter  %s", before, after)
			}
			if !strings.Contains(left, tc.wantLeftSub) || strings.Contains(left, tc.wantRightSub) {
				t.Errorf("left branch = %s", left)
			}
			if !strings.Contains(right, tc.wantRightSub) || strings.Contains(right, tc.wantLeftSub) {
				t.Errorf("right branch = %s", right)
			}
		})
	}
}
