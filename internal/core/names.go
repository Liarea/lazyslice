// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Liarea/lazyslice/internal/dsn"
	"github.com/Liarea/lazyslice/internal/event"
	"github.com/Liarea/lazyslice/internal/extract"
	"github.com/Liarea/lazyslice/internal/introspect"
	"github.com/Liarea/lazyslice/internal/load"
	"github.com/Liarea/lazyslice/internal/load/ddl"
	"github.com/Liarea/lazyslice/internal/pg"
	"github.com/Liarea/lazyslice/internal/pipeline"
	"github.com/Liarea/lazyslice/internal/plan"
	"github.com/Liarea/lazyslice/internal/ref"
	"github.com/Liarea/lazyslice/internal/transform"
	"github.com/Liarea/lazyslice/internal/verify"
	"github.com/Liarea/lazyslice/mask"
)

// sourceShapes is every statement shape the run may send to the source before
// the plan exists: introspect's and the planner's. Extract's and verify's are
// built from the plan and registered later (run.registerShapes).
//
// The conversion from each stage's own Statement to pg.Shape is core's job by
// construction: ARCHITECTURE.md section 2's import graph has the stage packages
// importing pipeline and nothing else of the tree, so the wiring that owns both
// sides is the only place that can.
func sourceShapes() []pg.Shape {
	var out []pg.Shape
	for _, s := range introspect.Shapes() {
		out = append(out, pg.Shape{Name: s.Name, SQL: s.SQL})
	}
	for _, s := range plan.Shapes() {
		out = append(out, pg.Shape{Name: s.Name, SQL: s.SQL})
	}
	return out
}

// asStop turns a stage's own refusal into the one type cmd/lazyslice reads.
//
// Every stage returns its own refusal — the stages take no event.Sink and core
// is the only producer of events (ARCHITECTURE.md section 7) — and each carries
// the event code and the ADR-005 exit that go with it. This is where the four
// become one, and it is deliberately exhaustive: an error no stage claimed is
// exit 1, never a code a CI job branches on.
func asStop(err error) error {
	if err == nil {
		return nil
	}
	var already *Stop
	if errors.As(err, &already) {
		return already
	}

	var planRefusal *plan.Refusal
	if errors.As(err, &planRefusal) {
		return &Stop{
			Code: planRefusal.Code, Exit: planRefusal.Exit,
			Table: planRefusal.Table, Column: planRefusal.Column,
			Args: planRefusal.Args, Message: planRefusal.Message, err: err,
		}
	}

	var extractRefusal *extract.Refusal
	if errors.As(err, &extractRefusal) {
		return &Stop{
			Code: extractRefusal.Code, Exit: extractRefusal.Exit, Table: extractRefusal.Table,
			Args: event.Args{
				event.ArgTable:  extractRefusal.Table.String(),
				event.ArgReason: extractRefusal.SQLState,
			},
			Message: extractRefusal.Error(), err: err,
		}
	}

	var transformRefusal *transform.Refusal
	if errors.As(err, &transformRefusal) {
		return &Stop{
			Code: transformRefusal.Code, Exit: transformRefusal.Exit,
			Table: transformRefusal.Col.Table, Column: transformRefusal.Col.Column,
			Args: event.Args{
				event.ArgTable:  transformRefusal.Col.Table.String(),
				event.ArgColumn: transformRefusal.Col.Column,
				event.ArgReason: transformRefusal.Masker,
			},
			Message: transformRefusal.Error(), err: err,
		}
	}

	var loadRefusal *load.Refusal
	if errors.As(err, &loadRefusal) {
		args := event.Args{
			event.ArgTable:  loadRefusal.Table.String(),
			event.ArgColumn: loadRefusal.Object,
			event.ArgReason: loadRefusal.SQLState,
			// The count a lock-and-recheck refusal names: how many rows the
			// table held when the gate had approved it as empty
			// (ARCHITECTURE.md section 11.2). It is zero for every other load
			// refusal, whose templates do not reference {count}.
			event.ArgCount: strconv.FormatInt(loadRefusal.Rows, 10),
		}
		// load.refused.target_changed prints {reason} instead of SQLState,
		// which is always empty for it anyway (the refusal is never a
		// PgError): dropOne's own per-table recheck names the row count it
		// found under its lock, and T-0242's whole-target recheck below names
		// a *set* of tables instead, with no row count for any of them —
		// pg.ProbeEmptiness never counts rows, the same reason the gate's own
		// probe does not (internal/pg/probe.go). Every other load refusal
		// keeps SQLState in {reason}, unchanged.
		if loadRefusal.Code == load.CodeRefusedTargetChanged {
			args[event.ArgReason] = targetChangedReason(loadRefusal)
			if len(loadRefusal.Tables) > 0 {
				args[event.ArgTable] = joinTableRefs(loadRefusal.Tables)
				args[event.ArgCount] = strconv.Itoa(len(loadRefusal.Tables))
			}
		}
		return &Stop{
			Code: loadRefusal.Code, Exit: loadRefusal.Exit, Table: loadRefusal.Table,
			Column:  loadRefusal.Object,
			Args:    args,
			Message: loadRefusal.Error(), err: err,
		}
	}

	// internal/load/ddl's refusal is a sixth type and it arrives unwrapped:
	// run.go's planStage calls ddl.Recreatable and returns what it gets (before
	// T-0097 it was load.Load that did, as its first statement). Without this
	// case it fell through to the final wrap below and an
	// operator whose Mastodon or GitLab schema has a column default calling one
	// of the application's own functions -- ARCHITECTURE.md §11.1's exit 13,
	// with the table, the column and the dependency all named inside the
	// message -- was told "lazyslice failed for a reason it has no code for; run
	// with --debug" and given exit 1 to branch on
	// (testdata/regressions/002-function-default-refusal-uncoded.sql).
	//
	// The refusal itself is unchanged and stays: §11.1 has no flag that drops
	// the default and carries on. Where it is raised is no longer owed either:
	// §11.1 says at plan and T-0097 moved it there, so this case now converts a
	// refusal that arrives from planStage rather than from the loader.
	var ddlRefusal *ddl.Refusal
	if errors.As(err, &ddlRefusal) {
		return &Stop{
			Code: ddlRefusal.Code, Exit: ddlRefusal.Exit,
			Table: ddlRefusal.Table, Column: ddlRefusal.Object,
			Args: event.Args{
				event.ArgTable:  ddlRefusal.Table.String(),
				event.ArgColumn: ddlRefusal.Object,
				event.ArgReason: ddlRefusal.Dependency,
			},
			// The sentence, not ddlRefusal.Error(): that one prefixes its own
			// code, and Refusal.Error() prefixes it again, so the operator saw
			// "target.schema.not_recreatable.function: ddl:
			// target.schema.not_recreatable.function: ..." twice over.
			Message: ddlRefusalMessage(ddlRefusal), err: err,
		}
	}

	var verifyRefusal *verify.Refusal
	if errors.As(err, &verifyRefusal) {
		return &Stop{
			Code: verifyRefusal.Code, Exit: verifyRefusal.Exit,
			Table: verifyRefusal.Table, Column: verifyRefusal.Column,
			Args: event.Args{
				event.ArgTable:  verifyRefusal.Table.String(),
				event.ArgColumn: verifyRefusal.Column,
				event.ArgCount:  strconv.FormatInt(verifyRefusal.Count, 10),
				event.ArgReason: verifyRefusal.Reason,
			},
			Message: verifyRefusal.Error(), err: err,
		}
	}

	// A cancellation no stage claimed is SIGINT or SIGTERM (cmd/lazyslice
	// installs the handler), and it is exit 130, not exit 1. It is mapped here
	// rather than only in cmd/lazyslice so that the Error event core sends
	// carries the number the process exits with: run.report is the only place a
	// failure becomes an event, and an event saying exit 1 beside a process
	// returning 130 is a CI job branching on the wrong one. Every stage refusal
	// is converted above, so a refusal that merely *caused* a cancellation never
	// reaches this line.
	if errors.Is(err, context.Canceled) {
		return wrap(CodeInterrupted, exitInterrupted, err, "interrupted")
	}

	// An error no stage claimed reaches here with an Error() text nobody has
	// reviewed for a row value — it is not one of the six refusal types
	// above, each of which builds Message from fields THREAT_MODEL.md T4
	// already accounts for.
	return UnclaimedStop(err)
}

// UnclaimedStop builds the *Stop for an error no stage's typed refusal
// recognised: asStop's exhaustive fallback, factored out so there is exactly
// one place that builds an Unclaimed Stop rather than two copies that could
// drift apart. Message becomes *Stop.Error()'s text, which cmd/lazyslice's
// renderSafe prints unconditionally for every *core.Stop that is not
// Unclaimed (T-0212 review, finding 1): copying err.Error() here would
// reintroduce the leak renderSafe exists to close, on the one path renderSafe
// cannot see through (asStop runs before report ever gets the error).
// PanicSummary's rule — type only, never the message — is reused rather than
// restated a third time (it already covers panicError.Error and
// transform.reasonSummary); the original err stays reachable through
// Stop.Unwrap for --debug. The Stop is also marked Unclaimed, so renderSafe
// does not have to trust that this call site (or any future one shaped like
// it) got PanicSummary right — belt and braces for the one Stop constructor
// unbounded in what error type reaches it.
//
// It is exported so that cmd/lazyslice's tests can build a genuinely
// Unclaimed Stop the same way asStop does, rather than constructing a
// &core.Stop{...} literal that is always claimed (T-0212 fix round, finding
// 2): the && !stop.Unclaimed() guard at renderSafe's allowlist case has no
// other way to be driven from outside this package.
func UnclaimedStop(err error) *Stop {
	s := wrap(CodeInternal, exitInternal, err, "%s", PanicSummary(err))
	s.unclaimed = true
	return s
}

// ddlRefusalMessage renders internal/load/ddl's refusal as one sentence, naming
// the object the way ddl.Refusal.Error() does — table-qualified when there is a
// table, bare when the dependency is on an index or a constraint — and without
// the event code, which Refusal.Error() and the renderer both add for
// themselves.
func ddlRefusalMessage(r *ddl.Refusal) string {
	where := r.Object
	if r.Table.Name != "" {
		where = r.Table.String() + "." + r.Object
	}
	return fmt.Sprintf("%s depends on %s, which lazyslice does not recreate", where, r.Dependency)
}

// gateCode is the event code the gate's verdict carries, with a fallback for a
// refusal that arrived with none: an eligibility with no reason is still a
// refusal, and the line has to say something.
func gateCode(e pipeline.Eligibility) event.Code {
	if e.Reason != "" {
		return e.Reason
	}
	return pg.CodeProbeFailed
}

// refusedTables names the tables the emptiness check found occupied, in order,
// for the refusal's {reason}. It is a list of identifiers and never a count of
// rows: the gate does not count them (pg.RowsNotCounted).
func refusedTables(e pipeline.Eligibility) string {
	if len(e.RowCounts) == 0 {
		return ""
	}
	names := make([]string, 0, len(e.RowCounts))
	for t := range e.RowCounts {
		names = append(names, t.String())
	}
	sort.Strings(names)
	const most = 5
	if len(names) > most {
		return strings.Join(names[:most], ", ") +
			" and " + strconv.Itoa(len(names)-most) + " more"
	}
	return strings.Join(names, ", ")
}

// notEmptyReason is target.refused.not_empty's {reason}: why the tables its
// {table} names stop the run, and the flag that settles it (T-0327).
//
// A marker the gate found and could not bind is the case dogfood session 2
// hit — a target holding lazyslice's copy of a different source — and the
// line used to say only "not empty", which reads as somebody else's data.
// internal/pg reports that the marker is unbound and not why, so the words
// cover both ways it can be: another source, or tables changed by hand after
// the load (ARCHITECTURE.md section 11.2's binding is to the source and the
// catalog both).
func notEmptyReason(e pipeline.Eligibility) string {
	if e.Marked && !e.MarkerBound {
		return "it holds a copy of another source — lazyslice's marker there is not bound to this source, " +
			"or its tables changed after lazyslice loaded them; name an empty database with --target"
	}
	return "lazyslice loads only into an empty database or into its own copy of this source; " +
		"name an empty database with --target"
}

// targetChangedReason renders load.refused.target_changed's {reason}: the
// row count dropOne's own per-table recheck found under its lock (T-0130),
// or, for T-0242's whole-target recheck, the fact that the tables it named
// were never part of the plan the gate approved in the first place.
func targetChangedReason(r *load.Refusal) string {
	if len(r.Tables) == 1 {
		return "it was not part of the plan the gate approved, and it now holds rows"
	}
	if len(r.Tables) > 1 {
		return strconv.Itoa(len(r.Tables)) +
			" tables were not part of the plan the gate approved, and they now hold rows"
	}
	return "it was approved empty and now holds " + strconv.FormatInt(r.Rows, 10) + " row(s)"
}

// joinTableRefs names a list of tables for a refusal's {table} placeholder,
// capped and sorted the way refusedTables above caps and sorts a map of
// them: identifiers only, in order, never a row.
func joinTableRefs(tables []ref.TableRef) string {
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		names = append(names, t.String())
	}
	sort.Strings(names)
	const most = 5
	if len(names) > most {
		return strings.Join(names[:most], ", ") + " and " + strconv.Itoa(len(names)-most) + " more"
	}
	return strings.Join(names, ", ")
}

// readOnlyRoleStatement is the block ARCHITECTURE.md section 9 prints as the
// loudest lines in the header when the source role can write: the statements
// that create a read-only role, with this database's own names substituted.
// schemas are the source's schemas that hold tables; a role granted only
// public cannot read a table anywhere else, and the run it was recommended
// for would stop at plan on the first one. No schemas falls back to public.
//
// It is rendered from identifiers here rather than linked to a document,
// because "ends in a command, not a doc link" is the rule that section cites
// (research/SQLIT_STUDY.md section 5.5 Scenario C).
func readOnlyRoleStatement(r dsn.Ref, schemas []string) string {
	db := quoteIdent(r.Database)
	quoted := make([]string, 0, len(schemas))
	for _, s := range schemas {
		quoted = append(quoted, quoteIdent(s))
	}
	if len(quoted) == 0 {
		quoted = append(quoted, "public")
	}
	ns := strings.Join(quoted, ", ")
	return "CREATE ROLE lazyslice_ro LOGIN PASSWORD '…'; " +
		"GRANT CONNECT ON DATABASE " + db + " TO lazyslice_ro; " +
		"GRANT USAGE ON SCHEMA " + ns + " TO lazyslice_ro; " +
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + ns + " TO lazyslice_ro; " +
		// T-0241 (round-4 red team): without this grant, the cluster identity
		// ARCHITECTURE.md section 9 rule 1 falls back to under this role
		// degrades exactly the way the standby/primary shape needs it not
		// to — the postmaster start time disagrees between a standby and its
		// own primary by construction, and it is the one field left standing
		// once system_identifier is unreadable. The identity does not work
		// without this the way an earlier version of section 9 claimed;
		// granting it is what restores the one field that decides a
		// standby/primary pair correctly rather than falling to "unknown."
		"GRANT EXECUTE ON FUNCTION pg_control_system() TO lazyslice_ro;"
}

// standbySenderReason renders CodeSourceStandby's {reason} placeholder: the
// primary a standby is streaming from, when pg_stat_wal_receiver told us
// (T-0241), or nothing when it did not — an unreadable sender is not the same
// as not being a standby, only the detail is missing.
func standbySenderReason(r pg.ReplicaStatus) string {
	switch {
	case r.SenderHost != "" && r.SenderPort != "":
		return " (its primary is " + r.SenderHost + ":" + r.SenderPort + ")"
	case r.SenderHost != "":
		return " (its primary is " + r.SenderHost + ")"
	default:
		return ""
	}
}

// modeName is a step's mode as the plan prints it.
func modeName(m pipeline.Mode) string {
	switch m {
	case pipeline.ChildOK:
		return "child_ok"
	case pipeline.ParentOnly:
		return "parent_only"
	case pipeline.Lookup:
		return "lookup"
	case pipeline.SchemaOnly:
		return "schema_only"
	default:
		return "unknown"
	}
}

// stepRows is how many rows a step will move: the walked key count for
// ChildOK/ParentOnly, 0 for a table the plan never reaches (SchemaOnly), and
// a Lookup step's own row count. A Lookup step's Keys is nil by design
// (ARCHITECTURE.md §2 — it is copied whole, not walked), so that count has
// nowhere else to come from: T-0346 (the Orchestrator's Pagila evaluation)
// found a lookup's plan.step line reading "0 rows" while the plan's own
// estimate already added its rows in, because this function looked at
// nothing but Keys. internal/plan packs the count into the step's own Why
// (plan.ParseLookupRows's doc comment says where and why); stepWhy below is
// the same step's Why with that packing undone, for display.
func stepRows(s pipeline.Step) int64 {
	if s.Keys != nil {
		return int64(s.Keys.Len())
	}
	if _, n, ok := plan.ParseLookupRows(s.Why); ok {
		return n
	}
	return 0
}

// stepWhy is a step's Why as an operator reads it, with the row count
// internal/plan packed into a Lookup step's Why (plan.ParseLookupRows, T-0346)
// stripped back off: the plan.step line already carries that number in its
// own {count} slot (docs/ERRORS.md), and printing it a second time inside the
// sentence would say "109 rows, lookup; copied whole (109 rows)" for what a
// reader wants to read as "109 rows, lookup; copied whole".
func stepWhy(s pipeline.Step) string {
	if why, _, ok := plan.ParseLookupRows(s.Why); ok {
		return why
	}
	return s.Why
}

// hexKey is the text form of a masking key, which is what ./lazyslice.secret
// carries and what mask.ParseKey reads back.
func hexKey(k mask.Key) string { return hex.EncodeToString(k[:]) }

// ---------- resolving a name the operator typed ----------

// resolveTable turns the name in a flag or in the yml into a table of this
// source.
//
// A schema-qualified name is taken as it is. A bare name is resolved against the
// catalog and refused when it matches more than one schema: a flag that silently
// picked one of two tables would slice, or skip, the wrong one — and --skip-table
// on the wrong table is a table missing from the snapshot with nothing said.
func resolveTable(name string, schema *pipeline.Schema) (ref.TableRef, error) {
	parts, err := splitQualified(name)
	if err != nil {
		return ref.TableRef{}, err
	}
	switch len(parts) {
	case 2:
		if parts[0] == "" || parts[1] == "" {
			return ref.TableRef{}, fmt.Errorf("%q is not a schema-qualified table name", name)
		}
		return ref.TableRef{Schema: parts[0], Name: parts[1]}, nil
	case 1:
		return resolveBareTable(parts[0], name, schema)
	default:
		return ref.TableRef{}, fmt.Errorf("%q is not a table name: want SCHEMA.TABLE", name)
	}
}

// resolveType turns the name in an --allow-type-literal flag into the qualified name
// of an enum or a domain of this source, on the same rules resolveTable
// follows: a qualified name has to exist, a bare one has to be unambiguous, and
// a name that matches nothing is refused rather than stored.
//
// The refusal is the point. An opt-out that silently never applied looks
// exactly like one that did, and this one suppresses a refusal that exists to
// keep a person's value out of the target's catalog — so a typo that quietly
// left the rail in place would be reported as "lazyslice ignored my flag" and a
// typo that quietly took it away would be worse.
func resolveType(name string, schema *pipeline.Schema) (string, error) {
	if schema == nil {
		return "", fmt.Errorf("%q names no enum or domain in the source", name)
	}
	var names []string
	for typeName := range schema.Enums {
		names = append(names, typeName)
	}
	for _, d := range schema.Domains {
		names = append(names, d.Name)
	}
	sort.Strings(names)

	parts, err := splitQualified(name)
	if err != nil {
		return "", err
	}
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		want := parts[0] + "." + parts[1]
		for _, n := range names {
			if n == want {
				return n, nil
			}
		}
		return "", fmt.Errorf("%q names no enum or domain in the source", name)
	}
	if len(parts) != 1 || parts[0] == "" {
		return "", fmt.Errorf("%q is not a type name: want SCHEMA.TYPE", name)
	}
	var found []string
	for _, n := range names {
		if i := strings.LastIndex(n, "."); i >= 0 && n[i+1:] == parts[0] {
			found = append(found, n)
		} else if i < 0 && n == parts[0] {
			found = append(found, n)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("%q names no enum or domain in the source: qualify it as SCHEMA.TYPE", name)
	default:
		return "", fmt.Errorf("%q is in more than one schema (%s): qualify it",
			name, strings.Join(found, ", "))
	}
}

// typeFingerprint is sha256 over an enum's labels, in the catalog's own order,
// or a domain's definition text, truncated to eight hex characters — the same
// shape internal/introspect's columnFingerprint uses, for the same purpose:
// --allow-type-literal's yml-recorded opt-out (pipeline.TypeAllow.TypeFP)
// expires when it no longer matches, so a redefined enum or domain does not
// silently keep an exemption taken against a different definition.
//
// The second return is false when name names neither an enum nor a domain of
// this schema — dropped from the source, or never there — which is also
// "expired" for the opt-out's purpose: a type that is gone carries no literal
// for it to be about any more.
func typeFingerprint(name string, schema *pipeline.Schema) (string, bool) {
	if schema == nil {
		return "", false
	}
	if labels, ok := schema.Enums[name]; ok {
		sum := sha256.Sum256([]byte(strings.Join(labels, "\x00")))
		return hex.EncodeToString(sum[:])[:8], true
	}
	for _, d := range schema.Domains {
		if d.Name == name {
			sum := sha256.Sum256([]byte(d.Def))
			return hex.EncodeToString(sum[:])[:8], true
		}
	}
	return "", false
}

func resolveBareTable(bare, name string, schema *pipeline.Schema) (ref.TableRef, error) {
	if bare == "" {
		return ref.TableRef{}, fmt.Errorf("%q is not a table name", name)
	}
	var found []ref.TableRef
	if schema != nil {
		for i := range schema.Tables {
			if schema.Tables[i].Ref.Name == bare {
				found = append(found, schema.Tables[i].Ref)
			}
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return ref.TableRef{}, fmt.Errorf("%q names no table in the source: qualify it as SCHEMA.TABLE", name)
	default:
		names := make([]string, 0, len(found))
		for _, t := range found {
			names = append(names, t.String())
		}
		sort.Strings(names)
		return ref.TableRef{}, fmt.Errorf("%q is in more than one schema (%s): qualify it",
			name, strings.Join(names, ", "))
	}
}

// resolveColumn turns --unmask's TABLE.COL or SCHEMA.TABLE.COL into a column of
// this source.
//
// It refuses a name that matches nothing, and that is the point: --unmask is the
// one safety rail the operator can pull, and an opt-out that silently never
// applied is indistinguishable, in the output, from one that did.
func resolveColumn(name string, schema *pipeline.Schema) (ref.ColumnRef, error) {
	parts, err := splitQualified(name)
	if err != nil {
		return ref.ColumnRef{}, err
	}
	if len(parts) < 2 || len(parts) > 3 {
		return ref.ColumnRef{}, fmt.Errorf("%q is not a column name: want TABLE.COLUMN or SCHEMA.TABLE.COLUMN", name)
	}
	column := parts[len(parts)-1]
	table, err := resolveTable(strings.Join(quoteEach(parts[:len(parts)-1]), "."), schema)
	if err != nil {
		return ref.ColumnRef{}, err
	}
	if !hasColumn(schema, table, column) {
		return ref.ColumnRef{}, fmt.Errorf("%s has no column %q in the source", table, column)
	}
	return ref.ColumnRef{Table: table, Column: column}, nil
}

func hasColumn(schema *pipeline.Schema, t ref.TableRef, column string) bool {
	if schema == nil {
		return false
	}
	for i := range schema.Tables {
		if schema.Tables[i].Ref != t {
			continue
		}
		for _, c := range schema.Tables[i].Columns {
			if c.Name == column {
				return true
			}
		}
	}
	return false
}

// quoteEach re-quotes parts that were split apart, so that a name with a dot or
// an upper-case letter in it survives being taken to pieces and put back.
func quoteEach(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, quoteIdent(p))
	}
	return out
}

// quoteIdent quotes an identifier that is not already bare lower case, doubling
// an embedded quote, which is both SQL's rule and the yml's (internal/emit).
func quoteIdent(s string) string {
	bare := s != ""
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			bare = false
		}
		if !bare {
			break
		}
	}
	if bare {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// splitQualified splits a dotted, possibly-quoted name. A dot inside quotes is
// part of the identifier; "" inside a quoted part is one quote.
func splitQualified(s string) ([]string, error) {
	var parts []string
	var cur strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' && quoted && i+1 < len(s) && s[i+1] == '"':
			cur.WriteByte('"')
			i++
		case c == '"':
			quoted = !quoted
		case c == '.' && !quoted:
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if quoted {
		return nil, fmt.Errorf("%q has an unbalanced quote", s)
	}
	return append(parts, cur.String()), nil
}
