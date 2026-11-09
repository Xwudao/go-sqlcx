package sqlcx

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/Xwudao/go-sqlcx/internal/ast"
	"github.com/jackc/pgx/v5"
)

// Select is an immutable SELECT builder producing rows of type R. Every
// method returns a modified copy; a Select can be shared between goroutines
// and extended independently.
//
// Select is a thin typed wrapper: every clause lives in the non-generic
// selectCore and only the projection depends on R. Generic methods are
// instantiated once per row type (and stenciled per struct shape), so
// keeping their bodies to a single forwarding call keeps binaries small for
// schemas with many tables.
type Select[R any] struct {
	c    *selectCore
	proj []Projection[R]
}

// selectCore is the row-type independent state of a Select. A core is never
// modified after it has been returned to a caller; every builder step
// works on a copy.
type selectCore struct {
	st           ast.Select
	sources      []*relation
	orderKeys    []*columnKey
	limit        *int64
	defaultOrder bool // ORDER BY came from a sqlc query and is replaced by OrderBy
	checkStable  bool
	assumeStable bool
	seek         []SeekKey
	err          error
}

// Subquery is a statement usable inside another statement (EXISTS, IN,
// FROM, WITH, INSERT ... SELECT).
type Subquery interface {
	stmtNode() ast.Node
}

// SelectFields starts a SELECT with an explicit projection and no FROM
// clause; add one with From.
func SelectFields[R any](ps ...Projection[R]) Select[R] {
	return Select[R]{c: &selectCore{}, proj: slices.Clone(ps)}
}

// next returns q with core c.
func (q Select[R]) next(c *selectCore) Select[R] { return Select[R]{c: c, proj: q.proj} }

func (c *selectCore) clone() *selectCore {
	cp := *c
	return &cp
}

func (c *selectCore) fail(err error) *selectCore {
	if c.err != nil {
		return c
	}
	cp := c.clone()
	cp.err = err
	return cp
}

func (q Select[R]) stmtNode() ast.Node { return q.render() }

// From adds FROM items.
func (q Select[R]) From(srcs ...Source) Select[R] { return q.next(q.c.from(srcs)) }

func (c *selectCore) from(srcs []Source) *selectCore {
	c = c.clone()
	for _, s := range srcs {
		c.st.From = append(slices.Clip(c.st.From), s.sourceNode())
		c.sources = append(slices.Clip(c.sources), s.sourceRel())
	}
	return c
}

// Where adds conditions, ANDed with existing ones. Empty conditions are
// ignored.
func (q Select[R]) Where(conds ...Typed[bool]) Select[R] { return q.next(q.c.where(conds)) }

func (c *selectCore) where(conds []Typed[bool]) *selectCore {
	w := whereAnd(c.st.Where, conds)
	c = c.clone()
	c.st.Where = w
	return c
}

// WhereIf adds conditions only when ok is true.
func (q Select[R]) WhereIf(ok bool, conds ...Typed[bool]) Select[R] {
	if !ok {
		return q
	}
	return q.next(q.c.where(conds))
}

func whereAnd(existing ast.Node, conds []Typed[bool]) ast.Node {
	all := make([]Typed[bool], 0, len(conds)+1)
	if existing != nil {
		all = append(all, Value[bool]{existing})
	}
	all = append(all, conds...)
	return And(all...).n
}

func (c *selectCore) join(kind int, src Source, on []Typed[bool]) *selectCore {
	j := ast.Join{Kind: kind, Source: src.sourceNode()}
	if kind != ast.JoinCross {
		j.On = And(on...).n
		if j.On == nil {
			return c.fail(errors.New("sqlcx: JOIN requires at least one non-empty ON condition"))
		}
	}
	c = c.clone()
	c.st.Joins = append(slices.Clip(c.st.Joins), j)
	c.sources = append(slices.Clip(c.sources), src.sourceRel())
	return c
}

// Join adds INNER JOIN src ON conds (ANDed).
func (q Select[R]) Join(src Source, on ...Typed[bool]) Select[R] {
	return q.next(q.c.join(ast.JoinInner, src, on))
}

// LeftJoin adds LEFT JOIN src ON conds. Columns of src are NULL for
// unmatched rows: bind them with BindNull or EmbedNull.
func (q Select[R]) LeftJoin(src Source, on ...Typed[bool]) Select[R] {
	return q.next(q.c.join(ast.JoinLeft, src, on))
}

// RightJoin adds RIGHT JOIN src ON conds.
func (q Select[R]) RightJoin(src Source, on ...Typed[bool]) Select[R] {
	return q.next(q.c.join(ast.JoinRight, src, on))
}

// FullJoin adds FULL JOIN src ON conds.
func (q Select[R]) FullJoin(src Source, on ...Typed[bool]) Select[R] {
	return q.next(q.c.join(ast.JoinFull, src, on))
}

// CrossJoin adds CROSS JOIN src.
func (q Select[R]) CrossJoin(src Source) Select[R] {
	return q.next(q.c.join(ast.JoinCross, src, nil))
}

// With adds common table expressions.
func (q Select[R]) With(ctes ...*CTE) Select[R] { return q.next(q.c.with(ctes)) }

func (c *selectCore) with(ctes []*CTE) *selectCore {
	c = c.clone()
	c.st.With = addCTEs(c.st.With, ctes)
	return c
}

// Distinct sets SELECT DISTINCT.
func (q Select[R]) Distinct() Select[R] { return q.next(q.c.distinct(true, nil)) }

// DistinctOn sets SELECT DISTINCT ON (es...). PostgreSQL requires the
// leading ORDER BY terms to match.
func (q Select[R]) DistinctOn(es ...Expr) Select[R] {
	return q.next(q.c.distinct(false, nodes(es)))
}

func (c *selectCore) distinct(all bool, on []ast.Node) *selectCore {
	c = c.clone()
	c.st.Distinct = all
	c.st.DistinctOn = on
	return c
}

// GroupBy adds GROUP BY expressions.
func (q Select[R]) GroupBy(es ...Expr) Select[R] { return q.next(q.c.groupBy(es)) }

func (c *selectCore) groupBy(es []Expr) *selectCore {
	c = c.clone()
	c.st.GroupBy = append(slices.Clip(c.st.GroupBy), nodes(es)...)
	return c
}

// Having adds HAVING conditions (ANDed).
func (q Select[R]) Having(conds ...Typed[bool]) Select[R] { return q.next(q.c.having(conds)) }

func (c *selectCore) having(conds []Typed[bool]) *selectCore {
	h := whereAnd(c.st.Having, conds)
	c = c.clone()
	c.st.Having = h
	return c
}

// OrderBy appends ORDER BY terms. The default order of a sqlc query source
// is replaced by the first call.
func (q Select[R]) OrderBy(terms ...OrderTerm) Select[R] { return q.next(q.c.orderBy(terms)) }

func (c *selectCore) orderBy(terms []OrderTerm) *selectCore {
	c = c.clone()
	if c.defaultOrder {
		c.st.OrderBy = nil
		c.orderKeys = nil
		c.defaultOrder = false
	}
	if c.seek != nil {
		return c.fail(errors.New("sqlcx: OrderBy cannot be combined with SeekAfter; the seek keys define the order"))
	}
	c.st.OrderBy = append(slices.Clip(c.st.OrderBy), orderItems(terms)...)
	c.orderKeys = append(slices.Clip(c.orderKeys), orderKeysOf(terms)...)
	return c
}

// Integer is any built-in integer type, including named types such as
// those sqlc generates. Limit, Offset and Page accept it so callers can pass
// int32/int/uint values from requests or generated params without converting.
type Integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// toInt64 converts n to int64, reporting false when an unsigned value does
// not fit.
func toInt64[N Integer](n N) (int64, bool) {
	v := int64(n)
	return v, n < 0 || v >= 0
}

// intArg is an integer argument converted for the non-generic builder
// cores. raw keeps the original value for error messages when it does not
// fit in an int64.
type intArg struct {
	v   int64
	ok  bool
	raw any
}

// toIntArg is instantiated per integer type only, not per row type.
func toIntArg[N Integer](n N) intArg {
	v, ok := toInt64(n)
	a := intArg{v: v, ok: ok}
	if !ok {
		a.raw = n
	}
	return a
}

// Limit sets LIMIT n (bound as a parameter).
func (q Select[R]) Limit[N Integer](n N) Select[R] { return q.next(q.c.setLimit(toIntArg(n))) }

func (c *selectCore) setLimit(n intArg) *selectCore {
	if !n.ok {
		return c.fail(fmt.Errorf("sqlcx: LIMIT %d overflows int64", n.raw))
	}
	if n.v < 0 {
		return c.fail(fmt.Errorf("sqlcx: negative LIMIT %d", n.v))
	}
	c = c.clone()
	v := n.v
	c.st.Limit = param(v)
	c.limit = &v
	return c
}

// Offset sets OFFSET n (bound as a parameter).
func (q Select[R]) Offset[N Integer](n N) Select[R] { return q.next(q.c.setOffset(toIntArg(n))) }

func (c *selectCore) setOffset(n intArg) *selectCore {
	if !n.ok {
		return c.fail(fmt.Errorf("sqlcx: OFFSET %d overflows int64", n.raw))
	}
	if n.v < 0 {
		return c.fail(fmt.Errorf("sqlcx: negative OFFSET %d", n.v))
	}
	c = c.clone()
	c.st.Offset = param(n.v)
	return c
}

// Page sets LIMIT size OFFSET (page-1)*size for 1-based page numbers;
// pages below 1 are treated as page 1. page and size may be different
// integer types.
func (q Select[R]) Page[P, S Integer](page P, size S) Select[R] {
	return q.next(q.c.page(toIntArg(page), toIntArg(size)))
}

func (c *selectCore) page(page, size intArg) *selectCore {
	if !page.ok {
		return c.fail(fmt.Errorf("sqlcx: page %d overflows int64", page.raw))
	}
	if !size.ok {
		return c.fail(fmt.Errorf("sqlcx: page size %d overflows int64", size.raw))
	}
	p, sz := page.v, size.v
	if sz < 0 {
		return c.fail(fmt.Errorf("sqlcx: negative page size %d", sz))
	}
	p = max(p, 1)
	if sz > 0 && p-1 > math.MaxInt64/sz {
		return c.fail(fmt.Errorf("sqlcx: page %d of size %d overflows OFFSET", p, sz))
	}
	return c.setLimit(intArg{v: sz, ok: true}).setOffset(intArg{v: (p - 1) * sz, ok: true})
}

// LockOption modifies a row-locking clause.
type LockOption func(*ast.Lock)

// NoWait adds NOWAIT.
func NoWait() LockOption { return func(l *ast.Lock) { l.Wait = "NOWAIT" } }

// SkipLocked adds SKIP LOCKED.
func SkipLocked() LockOption { return func(l *ast.Lock) { l.Wait = "SKIP LOCKED" } }

// Of restricts the lock to the given sources.
func Of(srcs ...Source) LockOption {
	return func(l *ast.Lock) {
		for _, s := range srcs {
			l.Of = append(l.Of, s.sourceRel().q)
		}
	}
}

func (c *selectCore) lock(strength string, opts []LockOption) *selectCore {
	c = c.clone()
	l := ast.Lock{Strength: strength}
	for _, o := range opts {
		o(&l)
	}
	c.st.Locks = append(slices.Clip(c.st.Locks), l)
	return c
}

// ForUpdate adds FOR UPDATE.
func (q Select[R]) ForUpdate(opts ...LockOption) Select[R] {
	return q.next(q.c.lock("UPDATE", opts))
}

// ForNoKeyUpdate adds FOR NO KEY UPDATE.
func (q Select[R]) ForNoKeyUpdate(opts ...LockOption) Select[R] {
	return q.next(q.c.lock("NO KEY UPDATE", opts))
}

// ForShare adds FOR SHARE.
func (q Select[R]) ForShare(opts ...LockOption) Select[R] { return q.next(q.c.lock("SHARE", opts)) }

// ForKeyShare adds FOR KEY SHARE.
func (q Select[R]) ForKeyShare(opts ...LockOption) Select[R] {
	return q.next(q.c.lock("KEY SHARE", opts))
}

// Into replaces the projection, changing the row type to R2. Every other
// clause is kept:
//
//	rows, err := u.Query().Where(...).Into(
//	    sqlcx.Bind(u.ID, func(r *Summary) *int64 { return &r.ID }),
//	    sqlcx.Bind(u.Name, func(r *Summary) *string { return &r.Name }),
//	).All(ctx, db)
func (q Select[R]) Into[R2 any](ps ...Projection[R2]) Select[R2] {
	return Select[R2]{c: q.c, proj: slices.Clone(ps)}
}

// Values replaces the projection with the single expression e, producing a
// single-column query usable with InQuery, CompareAnyQuery, as a scalar
// subquery, or executed directly.
func (q Select[R]) Values[V any](e Typed[V]) Values[V] {
	return Values[V]{q: Select[V]{c: q.c, proj: []Projection[V]{valueField[V](e)}}}
}

// valueField scans the single expression e into the row value itself.
func valueField[V any](e Expr) Field[V] {
	return Field[V]{
		item: ast.SelectItem{X: exprNode(e)},
		bind: func(v *V) rowBinding { return rowBinding{targets: []any{v}} },
	}
}

// RequireStableOrder makes Build fail unless the ORDER BY covers a NOT NULL
// unique key of every source, which guarantees deterministic pagination.
func (q Select[R]) RequireStableOrder() Select[R] {
	c := q.c.clone()
	c.checkStable = true
	return q.next(c)
}

// AssumeStableOrder disables the order-stability check of SeekAfter and
// RequireStableOrder, for orders whose uniqueness the caller guarantees
// (for example over derived tables, whose keys are unknown).
func (q Select[R]) AssumeStableOrder() Select[R] {
	c := q.c.clone()
	c.assumeStable = true
	return q.next(c)
}

// SeekAfter implements keyset (cursor) pagination: it sets ORDER BY to the
// keys' orders and adds a WHERE condition selecting rows strictly after the
// given cursor values. The keys must be NOT NULL columns covering a unique
// key of every source (checked at Build) unless AssumeStableOrder is used.
//
//	q.SeekAfter(u.CreatedAt.Desc().After(cur.CreatedAt), u.ID.Desc().After(cur.ID)).Limit(20)
func (q Select[R]) SeekAfter(keys ...SeekKey) Select[R] { return q.next(q.c.seekAfter(keys)) }

func (c *selectCore) seekAfter(keys []SeekKey) *selectCore {
	if len(keys) == 0 {
		return c.fail(errors.New("sqlcx: SeekAfter requires at least one key"))
	}
	c = c.clone()
	if c.defaultOrder {
		c.st.OrderBy = nil
		c.orderKeys = nil
		c.defaultOrder = false
	}
	if len(c.st.OrderBy) > 0 {
		return c.fail(errors.New("sqlcx: SeekAfter cannot be combined with OrderBy; the seek keys define the order"))
	}
	c.seek = slices.Clone(keys)
	terms := make([]OrderTerm, len(keys))
	for i, k := range keys {
		terms[i] = k.order
	}
	c.st.OrderBy = orderItems(terms)
	c.orderKeys = orderKeysOf(terms)
	c.st.Where = whereAnd(c.st.Where, []Typed[bool]{seekCond(keys)})
	return c
}

// seekCond builds the keyset predicate. Uniform directions use a row
// comparison, which PostgreSQL can serve from a composite index; mixed
// directions expand to (k1 > v1) OR (k1 = v1 AND k2 < v2) ...
func seekCond(keys []SeekKey) Cond {
	uniform := true
	for _, k := range keys[1:] {
		if k.order.orderItem().Desc != keys[0].order.orderItem().Desc {
			uniform = false
		}
	}
	op := func(desc bool) string {
		if desc {
			return "<"
		}
		return ">"
	}
	if uniform {
		if len(keys) == 1 {
			it := keys[0].order.orderItem()
			return compare(it.X, op(it.Desc), keys[0].val)
		}
		l := &ast.Tuple{}
		r := &ast.Tuple{}
		for _, k := range keys {
			l.Items = append(l.Items, k.order.orderItem().X)
			r.Items = append(r.Items, k.val)
		}
		return compare(l, op(keys[0].order.orderItem().Desc), r)
	}
	var ors []Typed[bool]
	for i := range keys {
		var ands []Typed[bool]
		for j := 0; j < i; j++ {
			ands = append(ands, compare(keys[j].order.orderItem().X, "=", keys[j].val))
		}
		it := keys[i].order.orderItem()
		ands = append(ands, compare(it.X, op(it.Desc), keys[i].val))
		ors = append(ors, And(ands...))
	}
	return Or(ors...)
}

func orderKeysOf(terms []OrderTerm) []*columnKey {
	out := make([]*columnKey, 0, len(terms))
	for _, t := range terms {
		if t == nil {
			continue
		}
		out = append(out, t.orderKey())
	}
	return out
}

// checkOrderStable verifies that the order covers a NOT NULL unique key of
// every source.
func checkOrderStable(sources []*relation, keys []*columnKey, nullsMustBeAbsent bool) error {
	if len(sources) == 0 {
		return errors.New("sqlcx: order stability cannot be checked for a query without sources")
	}
	for i, k := range keys {
		if k == nil {
			return fmt.Errorf("sqlcx: ORDER BY term %d is not a column, so its uniqueness is unknown (use AssumeStableOrder)", i+1)
		}
		if nullsMustBeAbsent && !k.notNull {
			return fmt.Errorf("sqlcx: keyset column %s.%s is nullable; keyset pagination requires NOT NULL keys", k.owner.display, k.name)
		}
	}
	for _, src := range sources {
		covered := false
		for _, uk := range src.stableKeys() {
			all := true
			for _, c := range uk {
				found := false
				for _, k := range keys {
					if k.owner == src && k.name == c {
						found = true
						break
					}
				}
				if !found {
					all = false
					break
				}
			}
			if all {
				covered = true
				break
			}
		}
		if !covered {
			var hint string
			if sk := src.stableKeys(); len(sk) > 0 {
				parts := make([]string, len(sk))
				for i, k := range sk {
					parts[i] = "(" + strings.Join(k, ", ") + ")"
				}
				hint = "; add one of " + strings.Join(parts, " or ")
			} else {
				hint = "; the source has no known NOT NULL unique key (use AssumeStableOrder if the order is unique)"
			}
			return fmt.Errorf("sqlcx: ORDER BY does not cover a unique key of %s%s", src.display, hint)
		}
	}
	return nil
}

// render renders the statement with the select list items.
func (c *selectCore) render(items []ast.SelectItem) ast.Node {
	if c.err != nil {
		return ast.ErrNode{Err: c.err}
	}
	if !c.assumeStable && (c.checkStable || c.seek != nil) {
		if err := checkOrderStable(c.sources, c.orderKeys, c.seek != nil); err != nil {
			return ast.ErrNode{Err: err}
		}
	}
	st := c.st
	st.Items = items
	return &st
}

func (q Select[R]) render() ast.Node { return q.c.render(selectItemsOf(q.proj)) }

func (q Select[R]) outputColumns() int { return len(selectItemsOf(q.proj)) }

// Build renders the statement.
func (q Select[R]) Build() (string, []any, error) { return ast.Render(q.render()) }

// SQL is Build without the arguments, for logging and tests.
func (q Select[R]) SQL() (string, error) {
	s, _, err := q.Build()
	return s, err
}

// query renders the statement and sends it to db.
func (c *selectCore) query(ctx context.Context, db DB, items []ast.SelectItem) (pgx.Rows, error) {
	sql, args, err := ast.Render(c.render(items))
	if err != nil {
		return nil, err
	}
	return db.Query(ctx, sql, args...)
}

// All executes the query and scans every row.
func (q Select[R]) All(ctx context.Context, db DB) ([]R, error) {
	rows, err := q.c.query(ctx, db, selectItemsOf(q.proj))
	if err != nil {
		return nil, err
	}
	return collect(rows, q.proj)
}

// AllPtrs is All returning pointers, for code written against sqlc's
// emit_result_struct_pointers option ([]*Model).
func (q Select[R]) AllPtrs(ctx context.Context, db DB) ([]*R, error) {
	rows, err := q.All(ctx, db)
	return pointers(rows), err
}

// AllAndCount returns the rows of the current page together with the total
// number of matching rows (Count, which ignores ORDER BY, LIMIT and OFFSET),
// the usual shape of a paginated list. The two statements run separately on
// db; pass a pgx.Tx with REPEATABLE READ isolation when they must see the
// same snapshot. When the total is zero the page query is skipped.
func (q Select[R]) AllAndCount(ctx context.Context, db DB) ([]R, int64, error) {
	total, err := q.Count(ctx, db)
	if err != nil || total == 0 {
		return nil, total, err
	}
	rows, err := q.All(ctx, db)
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// AllPtrsAndCount is AllAndCount returning pointers (see AllPtrs).
func (q Select[R]) AllPtrsAndCount(ctx context.Context, db DB) ([]*R, int64, error) {
	rows, total, err := q.AllAndCount(ctx, db)
	return pointers(rows), total, err
}

// One executes the query and returns its only row. It returns pgx.ErrNoRows
// when there is none and ErrTooManyRows when there is more than one. A
// LIMIT 2 is added when the query has no LIMIT.
func (q Select[R]) One(ctx context.Context, db DB) (R, error) {
	rows, err := q.c.oneQuery(ctx, db, selectItemsOf(q.proj))
	if err != nil {
		var zero R
		return zero, err
	}
	return single(rows, q.proj, true)
}

func (c *selectCore) oneQuery(ctx context.Context, db DB, items []ast.SelectItem) (pgx.Rows, error) {
	if c.st.Limit == nil {
		c = c.setLimit(intArg{v: 2, ok: true})
	}
	return c.query(ctx, db, items)
}

// First executes the query with LIMIT 1 and returns the first row, or
// pgx.ErrNoRows. The query must have an ORDER BY; otherwise "first" is not
// well defined and First returns ErrUnordered.
func (q Select[R]) First(ctx context.Context, db DB) (R, error) {
	rows, err := q.c.firstQuery(ctx, db, selectItemsOf(q.proj))
	if err != nil {
		var zero R
		return zero, err
	}
	return single(rows, q.proj, false)
}

func (c *selectCore) firstQuery(ctx context.Context, db DB, items []ast.SelectItem) (pgx.Rows, error) {
	if len(c.st.OrderBy) == 0 {
		return nil, ErrUnordered
	}
	if c.limit == nil || *c.limit > 1 {
		c = c.setLimit(intArg{v: 1, ok: true})
	}
	return c.query(ctx, db, items)
}

// Rows executes the query and yields rows one at a time. Breaking out of
// the loop closes the result set. The row value is reused only by copy, so
// yielded values may be retained.
func (q Select[R]) Rows(ctx context.Context, db DB) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		rows, err := q.c.query(ctx, db, selectItemsOf(q.proj))
		if err != nil {
			yield(zero, err)
			return
		}
		defer rows.Close()
		var r R
		plan := bindPlan(q.proj, &r)
		for rows.Next() {
			if err := scanRow(rows, &r, plan); err != nil {
				yield(zero, err)
				return
			}
			if !yield(r, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(zero, err)
		}
	}
}

// countStmt wraps the query as SELECT count(*) FROM (...) dropping ORDER BY,
// LIMIT, OFFSET and locks, which do not affect the number of matching rows
// for pagination purposes.
func (c *selectCore) countStmt(items []ast.SelectItem) ast.Node {
	inner := c.render(items)
	st, ok := inner.(*ast.Select)
	if !ok {
		return inner
	}
	cp := *st
	cp.OrderBy, cp.Limit, cp.Offset, cp.Locks = nil, nil, nil, nil
	if !cp.Distinct && len(cp.DistinctOn) == 0 {
		cp.Items = []ast.SelectItem{{X: ast.Keyword("1")}}
	}
	with := cp.With
	cp.With = nil
	return &ast.Select{
		With:  with,
		Items: []ast.SelectItem{{X: &ast.Func{Name: "count", Star: true}}},
		From:  []ast.Node{&ast.DerivedSource{Sub: &cp, Alias: &ast.NamedRel{Name: "sqlcx_count"}}},
	}
}

// CountSQL renders the statement used by Count.
func (q Select[R]) CountSQL() (string, []any, error) {
	return ast.Render(q.c.countStmt(selectItemsOf(q.proj)))
}

// Count returns the number of rows the query matches, ignoring ORDER BY,
// LIMIT and OFFSET.
func (q Select[R]) Count(ctx context.Context, db DB) (int64, error) {
	return q.c.count(ctx, db, selectItemsOf(q.proj))
}

func (c *selectCore) count(ctx context.Context, db DB, items []ast.SelectItem) (int64, error) {
	sql, args, err := ast.Render(c.countStmt(items))
	if err != nil {
		return 0, err
	}
	var n int64
	err = db.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

// ExistsSQL renders the statement used by Exists.
func (q Select[R]) ExistsSQL() (string, []any, error) {
	return q.c.existsSQL(selectItemsOf(q.proj))
}

func (c *selectCore) existsSQL(items []ast.SelectItem) (string, []any, error) {
	inner := c.render(items)
	if st, ok := inner.(*ast.Select); ok {
		cp := *st
		cp.Locks = nil
		inner = &cp
	}
	return ast.Render(&ast.Select{Items: []ast.SelectItem{{X: &ast.Exists{Sub: inner}}}})
}

// Exists reports whether the query matches at least one row.
func (q Select[R]) Exists(ctx context.Context, db DB) (bool, error) {
	return q.c.exists(ctx, db, selectItemsOf(q.proj))
}

func (c *selectCore) exists(ctx context.Context, db DB, items []ast.SelectItem) (bool, error) {
	sql, args, err := c.existsSQL(items)
	if err != nil {
		return false, err
	}
	var ok bool
	err = db.QueryRow(ctx, sql, args...).Scan(&ok)
	return ok, err
}

// Values is a single-column query of value type V.
type Values[V any] struct{ q Select[V] }

func (v Values[V]) node() ast.Node     { return &ast.Subquery{Stmt: v.q.render()} }
func (Values[V]) valueType(*V)         {}
func (Values[V]) scanType(*V)          {}
func (v Values[V]) stmtNode() ast.Node { return v.q.render() }

// Query returns the underlying Select.
func (v Values[V]) Query() Select[V] { return v.q }

// Build renders the statement.
func (v Values[V]) Build() (string, []any, error) { return v.q.Build() }

// All executes the query and returns the values.
func (v Values[V]) All(ctx context.Context, db DB) ([]V, error) { return v.q.All(ctx, db) }

// One executes the query and returns its only value.
func (v Values[V]) One(ctx context.Context, db DB) (V, error) { return v.q.One(ctx, db) }

func pointers[R any](rows []R) []*R {
	if rows == nil {
		return nil
	}
	out := make([]*R, len(rows))
	for i := range rows {
		out[i] = &rows[i]
	}
	return out
}

func scanRow[R any](rows pgx.Rows, r *R, plan scanPlan[R]) error {
	var zero R
	*r = zero
	for _, f := range plan.resets {
		f()
	}
	if err := rows.Scan(plan.targets...); err != nil {
		return err
	}
	for _, f := range plan.posts {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

func collect[R any](rows pgx.Rows, proj []Projection[R]) ([]R, error) {
	defer rows.Close()
	var out []R
	var r R
	plan := bindPlan(proj, &r)
	for rows.Next() {
		if err := scanRow(rows, &r, plan); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func single[R any](rows pgx.Rows, proj []Projection[R], exactlyOne bool) (R, error) {
	defer rows.Close()
	var r, zero R
	plan := bindPlan(proj, &r)
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return zero, err
		}
		return zero, pgx.ErrNoRows
	}
	if err := scanRow(rows, &r, plan); err != nil {
		return zero, err
	}
	if exactlyOne && rows.Next() {
		return zero, ErrTooManyRows
	}
	if err := rows.Err(); err != nil {
		return zero, err
	}
	return r, nil
}
