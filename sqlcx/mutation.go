package sqlcx

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Xwudao/go-sqlcx/internal/ast"
	"github.com/jackc/pgx/v5/pgconn"
)

// The mutation builders follow the layout of Select: the generic types are
// thin typed wrappers and every clause lives in a non-generic core, so the
// per-model instantiations stay small.

// Assignment is one SET column = value for a table with model M.
type Assignment[M any] struct{ assignment }

// assignment is the model independent part of an Assignment.
type assignment struct {
	a   ast.Assignment
	err error
}

func assignmentsOf[M any](as []Assignment[M]) []assignment {
	out := make([]assignment, len(as))
	for i, a := range as {
		out[i] = a.assignment
	}
	return out
}

func assignNode(name string, v ast.Node) assignment {
	return assignment{a: ast.Assignment{Column: name, Value: v}}
}

// Assign is column = v with a non-NULL value.
func Assign[M, V any](c Assignable[M, V], v V) Assignment[M] {
	return Assignment[M]{assignNode(c.column().name, param(v))}
}

// AssignExpr is column = e, for expressions such as c.Add(1) or a JSONB
// SetPath.
func AssignExpr[M, V any](c Assignable[M, V], e Typed[V]) Assignment[M] {
	return Assignment[M]{assignExpr(c.column().name, e)}
}

func assignExpr(name string, e Expr) assignment {
	if e == nil || e.node() == nil {
		return assignment{err: fmt.Errorf("sqlcx: empty expression assigned to %s", name)}
	}
	return assignNode(name, e.node())
}

// AssignNull is column = NULL. Only nullable columns are accepted.
func AssignNull[M any](c NullableColumn[M]) Assignment[M] {
	return Assignment[M]{assignNode(c.column().name, ast.Null)}
}

// AssignField is column = v where v has the model field type T, for example
// a pgtype.Text taken from a sqlc model. An invalid (Valid=false) value
// stores NULL, so this is the explicit way to write a possibly-NULL value.
func AssignField[M, T any](c FieldColumn[M, T], v T) Assignment[M] {
	return Assignment[M]{assignNode(c.column().name, param(v))}
}

// AssignDefault is column = DEFAULT.
func AssignDefault[M any](c ColumnOf[M]) Assignment[M] {
	return Assignment[M]{assignNode(c.column().name, ast.Default)}
}

// AssignExcluded is column = EXCLUDED.column, for ON CONFLICT DO UPDATE.
func AssignExcluded[M any](c ColumnOf[M]) Assignment[M] {
	return Assignment[M]{assignExcluded(c.column().name)}
}

func assignExcluded(name string) assignment {
	return assignNode(name, ast.Excluded{Name: name})
}

// assignArith is column = column op by, for Increment and Decrement.
func assignArith(c Expr, name, op string, by any) assignment {
	return assignNode(name, &ast.Binary{Op: op, L: c.node(), R: param(by), P: ast.PrecAdd})
}

func checkDuplicate(set []ast.Assignment, name string) error {
	for _, a := range set {
		if a.Column == name {
			return fmt.Errorf("sqlcx: column %s assigned more than once", name)
		}
	}
	return nil
}

// ---- UPDATE ----

// Update is an immutable UPDATE builder for a table with model M.
type Update[M any] struct {
	t *Table[M]
	c *updateCore
}

// updateCore is the model independent state of an Update; it is never
// modified after being returned.
type updateCore struct {
	st       ast.Update
	allowAll bool
	err      error
}

func (u Update[M]) next(c *updateCore) Update[M] { return Update[M]{t: u.t, c: c} }

func (c *updateCore) clone() *updateCore {
	cp := *c
	return &cp
}

func (c *updateCore) fail(err error) *updateCore {
	if c.err != nil {
		return c
	}
	cp := c.clone()
	cp.err = err
	return cp
}

func (c *updateCore) assign(as ...assignment) *updateCore {
	c = c.clone()
	for _, a := range as {
		if a.err != nil {
			return c.fail(a.err)
		}
		if err := checkDuplicate(c.st.Set, a.a.Column); err != nil {
			return c.fail(err)
		}
		c.st.Set = append(slices.Clip(c.st.Set), a.a)
	}
	return c
}

// Assign adds assignments.
func (u Update[M]) Assign(as ...Assignment[M]) Update[M] {
	return u.next(u.c.assign(assignmentsOf(as)...))
}

// Set assigns a non-NULL value. The value type is checked against the
// column at compile time:
//
//	u.Update().Set(u.Name, "Tim").Set(u.Age, 30)
func (u Update[M]) Set[V any](c Assignable[M, V], v V) Update[M] {
	return u.next(u.c.assign(assignNode(c.column().name, param(v))))
}

// SetExpr assigns an expression of the column's value type.
func (u Update[M]) SetExpr[V any](c Assignable[M, V], e Typed[V]) Update[M] {
	return u.next(u.c.assign(assignExpr(c.column().name, e)))
}

// SetNull assigns NULL; only nullable columns compile.
func (u Update[M]) SetNull(c NullableColumn[M]) Update[M] {
	return u.next(u.c.assign(assignNode(c.column().name, ast.Null)))
}

// SetField assigns a value of the model field type (see AssignField).
func (u Update[M]) SetField[T any](c FieldColumn[M, T], v T) Update[M] {
	return u.next(u.c.assign(assignNode(c.column().name, param(v))))
}

// SetDefault assigns DEFAULT.
func (u Update[M]) SetDefault(c ColumnOf[M]) Update[M] {
	return u.next(u.c.assign(assignNode(c.column().name, ast.Default)))
}

// Increment is column = column + by.
func (u Update[M]) Increment[V any](c interface {
	Assignable[M, V]
	Numeric
}, by V) Update[M] {
	return u.next(u.c.assign(assignArith(c, c.column().name, "+", by)))
}

// Decrement is column = column - by.
func (u Update[M]) Decrement[V any](c interface {
	Assignable[M, V]
	Numeric
}, by V) Update[M] {
	return u.next(u.c.assign(assignArith(c, c.column().name, "-", by)))
}

// From adds UPDATE ... FROM sources.
func (u Update[M]) From(srcs ...Source) Update[M] { return u.next(u.c.from(srcs)) }

func (c *updateCore) from(srcs []Source) *updateCore {
	c = c.clone()
	for _, s := range srcs {
		c.st.From = append(slices.Clip(c.st.From), s.sourceNode())
	}
	return c
}

// Where adds conditions (ANDed). Empty conditions are ignored.
func (u Update[M]) Where(conds ...Typed[bool]) Update[M] { return u.next(u.c.where(conds)) }

func (c *updateCore) where(conds []Typed[bool]) *updateCore {
	w := whereAnd(c.st.Where, conds)
	c = c.clone()
	c.st.Where = w
	return c
}

// WhereIf adds conditions only when ok is true. If no condition remains,
// the statement is still refused without AllowFullTable.
func (u Update[M]) WhereIf(ok bool, conds ...Typed[bool]) Update[M] {
	if !ok {
		return u
	}
	return u.next(u.c.where(conds))
}

// With adds common table expressions.
func (u Update[M]) With(ctes ...*CTE) Update[M] { return u.next(u.c.with(ctes)) }

func (c *updateCore) with(ctes []*CTE) *updateCore {
	c = c.clone()
	c.st.With = addCTEs(c.st.With, ctes)
	return c
}

// AllowFullTable permits an UPDATE without WHERE.
func (u Update[M]) AllowFullTable() Update[M] {
	c := u.c.clone()
	c.allowAll = true
	return u.next(c)
}

func (c *updateCore) render(returning []ast.SelectItem) ast.Node {
	if c.err != nil {
		return ast.ErrNode{Err: c.err}
	}
	if c.st.Where == nil && !c.allowAll {
		return ast.ErrNode{Err: ErrNoWhere}
	}
	st := c.st
	st.Returning = returning
	return &st
}

func (u Update[M]) stmtNode() ast.Node { return u.c.render(nil) }

// Build renders the statement.
func (u Update[M]) Build() (string, []any, error) { return ast.Render(u.c.render(nil)) }

// Exec executes the statement.
func (u Update[M]) Exec(ctx context.Context, db DB) (pgconn.CommandTag, error) {
	return execNode(ctx, db, u.c.render(nil))
}

// Returning adds RETURNING of every column, scanning into M.
func (u Update[M]) Returning() Returning[M] {
	return newReturning([]FieldSet[M]{u.t.self()}, u.c.render)
}

// ReturningInto adds RETURNING with an explicit projection.
func (u Update[M]) ReturningInto[R any](ps ...Projection[R]) Returning[R] {
	return newReturning(ps, u.c.render)
}

// ---- DELETE ----

// Delete is an immutable DELETE builder for a table with model M.
type Delete[M any] struct {
	t *Table[M]
	c *deleteCore
}

// deleteCore is the model independent state of a Delete; it is never
// modified after being returned.
type deleteCore struct {
	st       ast.Delete
	allowAll bool
}

func (d Delete[M]) next(c *deleteCore) Delete[M] { return Delete[M]{t: d.t, c: c} }

func (c *deleteCore) clone() *deleteCore {
	cp := *c
	return &cp
}

// Using adds DELETE ... USING sources.
func (d Delete[M]) Using(srcs ...Source) Delete[M] { return d.next(d.c.using(srcs)) }

func (c *deleteCore) using(srcs []Source) *deleteCore {
	c = c.clone()
	for _, s := range srcs {
		c.st.Using = append(slices.Clip(c.st.Using), s.sourceNode())
	}
	return c
}

// Where adds conditions (ANDed). Empty conditions are ignored.
func (d Delete[M]) Where(conds ...Typed[bool]) Delete[M] { return d.next(d.c.where(conds)) }

func (c *deleteCore) where(conds []Typed[bool]) *deleteCore {
	w := whereAnd(c.st.Where, conds)
	c = c.clone()
	c.st.Where = w
	return c
}

// WhereIf adds conditions only when ok is true. If no condition remains,
// the statement is still refused without AllowFullTable.
func (d Delete[M]) WhereIf(ok bool, conds ...Typed[bool]) Delete[M] {
	if !ok {
		return d
	}
	return d.next(d.c.where(conds))
}

// With adds common table expressions.
func (d Delete[M]) With(ctes ...*CTE) Delete[M] { return d.next(d.c.with(ctes)) }

func (c *deleteCore) with(ctes []*CTE) *deleteCore {
	c = c.clone()
	c.st.With = addCTEs(c.st.With, ctes)
	return c
}

// AllowFullTable permits a DELETE without WHERE.
func (d Delete[M]) AllowFullTable() Delete[M] {
	c := d.c.clone()
	c.allowAll = true
	return d.next(c)
}

func (c *deleteCore) render(returning []ast.SelectItem) ast.Node {
	if c.st.Where == nil && !c.allowAll {
		return ast.ErrNode{Err: ErrNoWhere}
	}
	st := c.st
	st.Returning = returning
	return &st
}

func (d Delete[M]) stmtNode() ast.Node { return d.c.render(nil) }

// Build renders the statement.
func (d Delete[M]) Build() (string, []any, error) { return ast.Render(d.c.render(nil)) }

// Exec executes the statement.
func (d Delete[M]) Exec(ctx context.Context, db DB) (pgconn.CommandTag, error) {
	return execNode(ctx, db, d.c.render(nil))
}

// Returning adds RETURNING of every column, scanning into M.
func (d Delete[M]) Returning() Returning[M] {
	return newReturning([]FieldSet[M]{d.t.self()}, d.c.render)
}

// ReturningInto adds RETURNING with an explicit projection.
func (d Delete[M]) ReturningInto[R any](ps ...Projection[R]) Returning[R] {
	return newReturning(ps, d.c.render)
}

// ---- INSERT ----

// Insert is an immutable INSERT builder for a table with model M. Rows are
// supplied either column by column for a single row (Set, SetExpr, ...),
// from models (Columns + Values), or from a query (FromQuery).
type Insert[M any] struct {
	t    *Table[M]
	c    *insertCore
	cols []ColumnOf[M] // set by Columns; read by Values
}

// insertCore is the model independent state of an Insert; it is never
// modified after being returned.
type insertCore struct {
	st      ast.Insert
	single  bool
	models  bool
	hasCols bool
	nCols   int
	err     error
}

func (in Insert[M]) next(c *insertCore) Insert[M] { return Insert[M]{t: in.t, c: c, cols: in.cols} }

func (c *insertCore) clone() *insertCore {
	cp := *c
	return &cp
}

func (c *insertCore) fail(err error) *insertCore {
	if c.err != nil {
		return c
	}
	cp := c.clone()
	cp.err = err
	return cp
}

func (c *insertCore) add(a assignment) *insertCore {
	if a.err != nil {
		return c.fail(a.err)
	}
	if c.models || c.st.Query != nil {
		return c.fail(errors.New("sqlcx: Set cannot be combined with Values or FromQuery"))
	}
	for _, col := range c.st.Columns {
		if col == a.a.Column {
			return c.fail(fmt.Errorf("sqlcx: column %s inserted more than once", col))
		}
	}
	c = c.clone()
	c.single = true
	c.st.Columns = append(slices.Clip(c.st.Columns), a.a.Column)
	var row []ast.Node
	if len(c.st.Rows) == 1 {
		row = slices.Clip(c.st.Rows[0])
	}
	c.st.Rows = [][]ast.Node{append(row, a.a.Value)}
	return c
}

// Set inserts a non-NULL value into the column (single-row insert).
func (in Insert[M]) Set[V any](c Assignable[M, V], v V) Insert[M] {
	return in.next(in.c.add(assignNode(c.column().name, param(v))))
}

// SetExpr inserts an expression (single-row insert).
func (in Insert[M]) SetExpr[V any](c Assignable[M, V], e Typed[V]) Insert[M] {
	return in.next(in.c.add(assignExpr(c.column().name, e)))
}

// SetNull inserts NULL into a nullable column (single-row insert).
func (in Insert[M]) SetNull(c NullableColumn[M]) Insert[M] {
	return in.next(in.c.add(assignNode(c.column().name, ast.Null)))
}

// SetField inserts a value of the model field type (single-row insert).
func (in Insert[M]) SetField[T any](c FieldColumn[M, T], v T) Insert[M] {
	return in.next(in.c.add(assignNode(c.column().name, param(v))))
}

// SetDefault inserts DEFAULT (single-row insert).
func (in Insert[M]) SetDefault(c ColumnOf[M]) Insert[M] {
	return in.next(in.c.add(assignNode(c.column().name, ast.Default)))
}

// columnNames returns the names of cols.
func columnNames[M any](cols []ColumnOf[M]) []string {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.column().name
	}
	return names
}

// Columns selects the columns written by Values and FromQuery. Columns not
// listed receive their defaults.
func (in Insert[M]) Columns(cols ...ColumnOf[M]) Insert[M] {
	cols = slices.Clone(cols)
	c := in.c.columns(columnNames(cols), cols != nil)
	if c.err != nil {
		return in.next(c)
	}
	return Insert[M]{t: in.t, c: c, cols: cols}
}

func (c *insertCore) columns(names []string, present bool) *insertCore {
	if c.single {
		return c.fail(errors.New("sqlcx: Columns cannot be combined with Set"))
	}
	if c.hasCols {
		return c.fail(errors.New("sqlcx: Columns called more than once"))
	}
	c = c.clone()
	c.hasCols = present
	c.nCols = len(names)
	c.st.Columns = names
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return c.fail(fmt.Errorf("sqlcx: column %s listed more than once", name))
		}
		seen[name] = true
	}
	return c
}

// Values appends one row per model, reading the fields of the selected
// Columns (multi-row insert). Field values are bound as-is, so an invalid
// pgtype value or a nil pointer stores NULL.
func (in Insert[M]) Values(ms ...M) Insert[M] {
	if err := in.c.valuesErr(); err != nil {
		return in.next(in.c.fail(err))
	}
	rows := make([][]ast.Node, len(ms))
	for i := range ms {
		row := make([]ast.Node, len(in.cols))
		for j, c := range in.cols {
			row[j] = param(c.fieldValue(&ms[i]))
		}
		rows[i] = row
	}
	return in.next(in.c.appendRows(rows))
}

func (c *insertCore) valuesErr() error {
	if !c.hasCols {
		return errors.New("sqlcx: Values requires Columns")
	}
	if c.st.Query != nil {
		return errors.New("sqlcx: Values cannot be combined with FromQuery")
	}
	return nil
}

func (c *insertCore) appendRows(rows [][]ast.Node) *insertCore {
	c = c.clone()
	c.models = true
	c.st.Rows = append(slices.Clip(c.st.Rows), rows...)
	return c
}

// FromQuery inserts the rows of q (INSERT INTO t (columns) SELECT ...). The
// number of output columns of q must equal the number of Columns.
func (in Insert[M]) FromQuery(q interface {
	Subquery
	outputColumns() int
}) Insert[M] {
	return in.next(in.c.fromQuery(q))
}

func (c *insertCore) fromQuery(q interface {
	Subquery
	outputColumns() int
}) *insertCore {
	if !c.hasCols {
		return c.fail(errors.New("sqlcx: FromQuery requires Columns"))
	}
	if c.models {
		return c.fail(errors.New("sqlcx: FromQuery cannot be combined with Values"))
	}
	if n := q.outputColumns(); n != c.nCols {
		return c.fail(fmt.Errorf("sqlcx: INSERT lists %d columns but the query returns %d", c.nCols, n))
	}
	c = c.clone()
	c.st.Query = q.stmtNode()
	return c
}

// With adds common table expressions.
func (in Insert[M]) With(ctes ...*CTE) Insert[M] { return in.next(in.c.with(ctes)) }

func (c *insertCore) with(ctes []*CTE) *insertCore {
	c = c.clone()
	c.st.With = addCTEs(c.st.With, ctes)
	return c
}

// OnConflict starts an ON CONFLICT (columns) clause.
func (in Insert[M]) OnConflict(cols ...ColumnOf[M]) Conflict[M] {
	return Conflict[M]{in: in, oc: &ast.OnConflict{Columns: columnNames(cols)}}
}

// OnConflictConstraint starts an ON CONFLICT ON CONSTRAINT name clause.
func (in Insert[M]) OnConflictConstraint(name string) Conflict[M] {
	if err := ast.ValidateAlias(name); err != nil {
		in = in.next(in.c.fail(err))
	}
	return Conflict[M]{in: in, oc: &ast.OnConflict{Constraint: name}}
}

// OnConflictDoNothing adds ON CONFLICT DO NOTHING without a target.
func (in Insert[M]) OnConflictDoNothing() Insert[M] {
	return in.next(in.c.onConflict(&ast.OnConflict{DoNothing: true}))
}

func (c *insertCore) onConflict(oc *ast.OnConflict) *insertCore {
	c = c.clone()
	c.st.OnConflict = oc
	return c
}

// Conflict configures an ON CONFLICT clause.
type Conflict[M any] struct {
	in Insert[M]
	oc *ast.OnConflict // never modified after being stored
}

// Where sets the conflict target predicate (for partial unique indexes).
func (c Conflict[M]) Where(conds ...Typed[bool]) Conflict[M] {
	c.oc = conflictWhere(c.oc, conds)
	return c
}

func conflictWhere(oc *ast.OnConflict, conds []Typed[bool]) *ast.OnConflict {
	cp := *oc
	cp.TargetWhere = whereAnd(cp.TargetWhere, conds)
	return &cp
}

// DoNothing finishes the clause with DO NOTHING.
func (c Conflict[M]) DoNothing() Insert[M] { return c.in.next(c.in.c.doNothing(c.oc)) }

func (c *insertCore) doNothing(oc *ast.OnConflict) *insertCore {
	cp := *oc
	cp.DoNothing = true
	return c.onConflict(&cp)
}

// DoUpdate finishes the clause with DO UPDATE SET assignments (an upsert).
// Use AssignExcluded to copy the proposed values.
func (c Conflict[M]) DoUpdate(as ...Assignment[M]) Upsert[M] {
	return Upsert[M]{c.in.next(c.in.c.doUpdate(c.oc, assignmentsOf(as)))}
}

func (c *insertCore) doUpdate(oc *ast.OnConflict, as []assignment) *insertCore {
	set := *oc
	for _, a := range as {
		if a.err != nil {
			c = c.fail(a.err)
			continue
		}
		if err := checkDuplicate(set.Set, a.a.Column); err != nil {
			c = c.fail(err)
			continue
		}
		set.Set = append(slices.Clip(set.Set), a.a)
	}
	return c.onConflict(&set)
}

// DoUpdateExcluded is DoUpdate assigning EXCLUDED values to cols.
func (c Conflict[M]) DoUpdateExcluded(cols ...ColumnOf[M]) Upsert[M] {
	names := columnNames(cols)
	as := make([]assignment, len(names))
	for i, name := range names {
		as[i] = assignExcluded(name)
	}
	return Upsert[M]{c.in.next(c.in.c.doUpdate(c.oc, as))}
}

// Upsert is an INSERT with ON CONFLICT DO UPDATE.
type Upsert[M any] struct{ Insert[M] }

// Where adds the DO UPDATE ... WHERE condition: rows not matching it are
// left unchanged.
func (u Upsert[M]) Where(conds ...Typed[bool]) Upsert[M] {
	return Upsert[M]{u.next(u.c.upsertWhere(conds))}
}

func (c *insertCore) upsertWhere(conds []Typed[bool]) *insertCore {
	oc := *c.st.OnConflict
	oc.Where = whereAnd(oc.Where, conds)
	return c.onConflict(&oc)
}

func (c *insertCore) render(returning []ast.SelectItem) ast.Node {
	if c.err != nil {
		return ast.ErrNode{Err: c.err}
	}
	st := c.st
	if c.hasCols && !c.models && st.Query == nil {
		return ast.ErrNode{Err: errors.New("sqlcx: Columns requires Values or FromQuery")}
	}
	st.Returning = returning
	return &st
}

func (in Insert[M]) stmtNode() ast.Node { return in.c.render(nil) }

// Build renders the statement.
func (in Insert[M]) Build() (string, []any, error) { return ast.Render(in.c.render(nil)) }

// Exec executes the statement.
func (in Insert[M]) Exec(ctx context.Context, db DB) (pgconn.CommandTag, error) {
	return execNode(ctx, db, in.c.render(nil))
}

// Returning adds RETURNING of every column, scanning into M.
func (in Insert[M]) Returning() Returning[M] {
	return newReturning([]FieldSet[M]{in.t.self()}, in.c.render)
}

// ReturningInto adds RETURNING with an explicit projection.
func (in Insert[M]) ReturningInto[R any](ps ...Projection[R]) Returning[R] {
	return newReturning(ps, in.c.render)
}

// ---- RETURNING ----

// Returning is a data-modifying statement with a RETURNING clause producing
// rows of type R.
type Returning[R any] struct {
	proj   []Projection[R]
	render func([]ast.SelectItem) ast.Node
}

func newReturning[R any, P Projection[R]](ps []P, render func([]ast.SelectItem) ast.Node) Returning[R] {
	proj := make([]Projection[R], len(ps))
	for i, p := range ps {
		proj[i] = p
	}
	return Returning[R]{proj: proj, render: render}
}

func (r Returning[R]) stmtNode() ast.Node { return r.render(selectItemsOf(r.proj)) }

func (r Returning[R]) outputColumns() int { return len(selectItemsOf(r.proj)) }

// Build renders the statement.
func (r Returning[R]) Build() (string, []any, error) { return ast.Render(r.stmtNode()) }

// All executes the statement and scans every returned row.
func (r Returning[R]) All(ctx context.Context, db DB) ([]R, error) {
	sql, args, err := r.Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return collect(rows, r.proj)
}

// AllPtrs is All returning pointers (see Select.AllPtrs).
func (r Returning[R]) AllPtrs(ctx context.Context, db DB) ([]*R, error) {
	rows, err := r.All(ctx, db)
	return pointers(rows), err
}

// One executes the statement and returns its only returned row
// (pgx.ErrNoRows when none, ErrTooManyRows when several).
func (r Returning[R]) One(ctx context.Context, db DB) (R, error) {
	sql, args, err := r.Build()
	if err != nil {
		var zero R
		return zero, err
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		var zero R
		return zero, err
	}
	return single(rows, r.proj, true)
}

func execNode(ctx context.Context, db DB, n ast.Node) (pgconn.CommandTag, error) {
	sql, args, err := ast.Render(n)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return db.Exec(ctx, sql, args...)
}
