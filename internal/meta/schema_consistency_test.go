package meta

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"github.com/eimsound/lazy-observe/internal/db/ent/aiagent"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaiattempt"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaiattemptevent"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaijob"
	"github.com/eimsound/lazy-observe/internal/db/ent/profilemeta"
	dbschema "github.com/eimsound/lazy-observe/internal/db/schema"
)

var (
	sqlCreateTableRe = regexp.MustCompile(`(?i)^\s*CREATE\s+TABLE\s+([a-z0-9_]+)\s*\(`)
	sqlCreateIndexRe = regexp.MustCompile(
		`(?i)^\s*CREATE\s+(UNIQUE\s+)?INDEX\s+([a-z0-9_]+)\s+ON\s+([a-z0-9_]+)\s*\(([^)]+)\)(?:\s+WHERE\s+(.+))?$`,
	)
	pgTypeCastRe = regexp.MustCompile(`::(?:character\s+varying|text|integer|bigint|smallint|boolean)\b`)
	pgAnyArrayRe = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_]*)\s*=\s*ANY\s*\(\s*ARRAY\s*\[([^\]]+)\]\s*\)`)
)

func formatIndexWhereSuffix(where string) string {
	norm := normalizeIndexWhere(where)
	if norm == "" {
		return ""
	}
	return " where=" + norm
}

// normalizeIndexWhere canonicalizes SQLite, PostgreSQL pg_get_expr, and Ent
// IndexWhere predicates so equivalent partial-index filters compare equal
// while semantic differences (including partial vs. total indexes) fail.
func normalizeIndexWhere(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for {
		trimmed := stripOuterParens(s)
		if trimmed == s {
			break
		}
		s = trimmed
	}
	s = pgTypeCastRe.ReplaceAllString(s, "")
	for {
		replaced := pgAnyArrayRe.ReplaceAllString(s, "$1 IN ($2)")
		if replaced == s {
			break
		}
		s = replaced
	}
	for {
		trimmed := stripOuterParens(s)
		if trimmed == s {
			break
		}
		s = trimmed
	}
	// Lowercase and collapse whitespace outside single-quoted string literals.
	var b strings.Builder
	inQuote := false
	prevSpace := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					b.WriteByte(s[i])
					continue
				}
				inQuote = false
			}
			prevSpace = false
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
			b.WriteByte(ch)
			prevSpace = false
		case '"':
			// Strip identifier quoting differences between dialects.
		case ' ', '\t', '\n', '\r':
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			if ch >= 'A' && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			b.WriteByte(ch)
			prevSpace = false
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.ReplaceAll(out, "( ", "(")
	out = strings.ReplaceAll(out, " )", ")")
	out = strings.ReplaceAll(out, " ,", ",")
	return out
}

func stripOuterParens(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return s
	}
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i < len(s)-1 {
				return s
			}
		}
	}
	if depth != 0 {
		return s
	}
	return strings.TrimSpace(s[1 : len(s)-1])
}

func TestBaselineSQLDeclarationsMatchAcrossDialects(t *testing.T) {
	extract := func(path string) (tables []string, indexes []string) {
		raw, err := migrationFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		// Collapse multiline CREATE INDEX definitions into one logical statement.
		for _, stmt := range strings.Split(string(raw), ";") {
			normalized := strings.Join(strings.Fields(strings.TrimSpace(stmt)), " ")
			if normalized == "" {
				continue
			}
			if m := sqlCreateTableRe.FindStringSubmatch(normalized); m != nil {
				tables = append(tables, strings.ToLower(m[1]))
				continue
			}
			if m := sqlCreateIndexRe.FindStringSubmatch(normalized); m != nil {
				unique := strings.TrimSpace(m[1]) != ""
				cols := strings.ReplaceAll(strings.ToLower(m[4]), `"`, "")
				cols = strings.Join(strings.Fields(cols), " ")
				indexes = append(
					indexes,
					fmt.Sprintf(
						"%s.%s:unique=%t(%s)%s",
						strings.ToLower(m[3]),
						strings.ToLower(m[2]),
						unique,
						cols,
						formatIndexWhereSuffix(m[5]),
					),
				)
			}
		}
		sort.Strings(tables)
		sort.Strings(indexes)
		return tables, indexes
	}

	sqliteTables, sqliteIndexes := extract("migrations/001_baseline.sql")
	pgTables, pgIndexes := extract("migrations/postgres/001_baseline.sql")
	if !reflect.DeepEqual(sqliteTables, pgTables) {
		t.Fatalf("baseline tables differ:\nsqlite: %v\npostgres: %v", sqliteTables, pgTables)
	}
	if !reflect.DeepEqual(sqliteIndexes, pgIndexes) {
		t.Fatalf("baseline explicit indexes differ:\nsqlite: %v\npostgres: %v", sqliteIndexes, pgIndexes)
	}
	tableSet := make(map[string]bool, len(sqliteTables))
	for _, tbl := range sqliteTables {
		tableSet[tbl] = true
	}
	for _, required := range []string{
		"replay_segments",
		"deleted_project_slugs",
		"notification_outbox",
		"source_map_upload_pins",
		"source_map_sweep_claims",
		"project_members",
		"user_api_token_projects",
		"project_ai_configs",
		"issue_ai_jobs",
		"issue_ai_job_requests",
		"issue_ai_context_snapshots",
		"issue_ai_attempts",
		"issue_ai_attempt_events",
		"ai_agent_tokens",
		"ai_agents",
		"auth_cache_state",
	} {
		if !tableSet[required] {
			t.Fatalf("baseline missing required table %q", required)
		}
	}
}

func TestSingleBaselineSetsMatch(t *testing.T) {
	versions := func(directory string) []string {
		entries, err := migrationEntries(migrationFiles, directory)
		if err != nil {
			t.Fatal(err)
		}
		var result []string
		for _, entry := range entries {
			result = append(result, entry.Name())
		}
		return result
	}
	if sqlite, postgres := versions(
		"migrations",
	), versions(
		"migrations/postgres",
	); !reflect.DeepEqual(
		sqlite,
		postgres,
	) {
		t.Fatalf("baseline sets differ: sqlite=%v postgres=%v", sqlite, postgres)
	} else if len(sqlite) != 1 ||
		sqlite[0] != "001_baseline.sql" {
		t.Fatalf("expected one pre-release baseline, got %v", sqlite)
	}
	for _, directory := range []string{"migrations", "migrations/postgres"} {
		definitions, err := loadMigrationDefinitions(directory)
		if err != nil {
			t.Fatal(err)
		}
		for _, definition := range definitions {
			decoded, err := hex.DecodeString(definition.checksum)
			if err != nil || len(decoded) != 32 {
				t.Fatalf("%s migration %d checksum=%q err=%v", directory, definition.version, definition.checksum, err)
			}
		}
	}
}

func TestBaselineMetadataAndChecksumEnforcement(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		directory := "migrations"
		if store.dialect == "postgres" {
			directory = "migrations/postgres"
		}
		definitions, err := loadMigrationDefinitions(directory)
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		func() {
			rows, err := store.db.Query(
				`SELECT version, name, checksum, app_version, duration_ms FROM schema_version ORDER BY version`,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var version int
				var durationMillis int64
				var name, checksum, appVersion string
				if err := rows.Scan(&version, &name, &checksum, &appVersion, &durationMillis); err != nil {
					t.Fatal(err)
				}
				if seen >= len(definitions) {
					t.Fatalf("unexpected extra migration history row version=%d", version)
				}
				definition := definitions[seen]
				if version != definition.version || name != definition.name || checksum != definition.checksum ||
					appVersion == "" ||
					durationMillis < 0 {
					t.Fatalf(
						"history row=(%d,%q,%q,%q,%d) definition=%#v",
						version,
						name,
						checksum,
						appVersion,
						durationMillis,
						definition,
					)
				}
				seen++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
		if seen != len(definitions) {
			t.Fatalf("history rows=%d want=%d", seen, len(definitions))
		}
		if _, err := store.db.Exec(
			bind(store.dialect, `UPDATE schema_version SET checksum = ? WHERE version = 1`),
			strings.Repeat("0", 64),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(
			context.Background(),
			store.dbURL,
		); err == nil ||
			!strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("checksum mismatch error=%v", err)
		}
	})
}

func TestMigratedSchemaEquivalent(t *testing.T) {
	if postgresAdminURL == "" {
		t.Skip("set LO_TEST_PG=1 to compare SQLite and PostgreSQL schemas")
	}
	ctx := context.Background()
	sqlite, err := OpenStore(ctx, t.TempDir()+"/meta.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	postgres := newPostgresTestStore(t)
	want := schemaColumns(t, sqlite)
	got := schemaColumns(t, postgres)
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("migrated table/column/type/nullability/default shape differs:\nsqlite: %v\npostgres: %v", want, got)
	}
	wantPKs := schemaPrimaryKeys(t, sqlite)
	gotPKs := schemaPrimaryKeys(t, postgres)
	if !reflect.DeepEqual(wantPKs, gotPKs) {
		t.Fatalf("migrated primary keys differ:\nsqlite: %v\npostgres: %v", wantPKs, gotPKs)
	}
	wantUniques := schemaUniqueConstraints(t, sqlite)
	gotUniques := schemaUniqueConstraints(t, postgres)
	if !reflect.DeepEqual(wantUniques, gotUniques) {
		t.Fatalf("migrated unique constraints differ:\nsqlite: %v\npostgres: %v", wantUniques, gotUniques)
	}
	wantIndexes := schemaIndexes(t, sqlite)
	gotIndexes := schemaIndexes(t, postgres)
	if !reflect.DeepEqual(wantIndexes, gotIndexes) {
		t.Fatalf("migrated indexes differ:\nsqlite: %v\npostgres: %v", wantIndexes, gotIndexes)
	}
	wantFKs := schemaForeignKeys(t, sqlite)
	gotFKs := schemaForeignKeys(t, postgres)
	if !reflect.DeepEqual(wantFKs, gotFKs) {
		t.Fatalf("migrated foreign keys differ:\nsqlite: %v\npostgres: %v", wantFKs, gotFKs)
	}
	assertSchemaCRUD(t, sqlite)
	assertSchemaCRUD(t, postgres)
}

func schemaPrimaryKeys(t *testing.T, store *Store) []string {
	t.Helper()
	ctx := context.Background()
	var result []string
	if store.dialect == "postgres" {
		rows, err := store.db.QueryContext(ctx, `
			SELECT t.relname,
				array_to_string(array(
					SELECT a.attname
					FROM unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
					ORDER BY k.ord
				), ',')
			FROM pg_index ix
			JOIN pg_class t ON t.oid = ix.indrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace
			WHERE n.nspname = 'public'
			  AND t.relname <> 'schema_version'
			  AND ix.indisprimary
			ORDER BY t.relname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, cols string
			if err := rows.Scan(&table, &cols); err != nil {
				t.Fatal(err)
			}
			result = append(result, fmt.Sprintf("%s:(%s)", table, cols))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(result)
		return result
	}
	names := sqliteTableNames(t, ctx, store.db)
	for _, table := range names {
		type pkCol struct {
			pos  int
			name string
		}
		var pkCols []pkCol
		func() {
			rows, err := store.db.QueryContext(ctx, `PRAGMA table_info("`+table+`")`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var cid, notNull, pk int
				var name, typ string
				var defaultValue any
				if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
					t.Fatal(err)
				}
				if pk > 0 {
					pkCols = append(pkCols, pkCol{pos: pk, name: name})
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
		if len(pkCols) > 0 {
			sort.Slice(pkCols, func(i, j int) bool { return pkCols[i].pos < pkCols[j].pos })
			cols := make([]string, len(pkCols))
			for i, c := range pkCols {
				cols[i] = c.name
			}
			result = append(result, fmt.Sprintf("%s:(%s)", table, strings.Join(cols, ",")))
		}
	}
	sort.Strings(result)
	return result
}

func sqliteTableNames(t *testing.T, ctx context.Context, db *sql.DB) []string {
	t.Helper()
	tables, err := db.QueryContext(
		ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> 'schema_version' ORDER BY name`,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer tables.Close()
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := tables.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func schemaUniqueConstraints(t *testing.T, store *Store) []string {
	t.Helper()
	ctx := context.Background()
	var result []string
	if store.dialect == "postgres" {
		rows, err := store.db.QueryContext(ctx, `
			SELECT t.relname,
				array_to_string(array(
					SELECT a.attname || CASE WHEN (ix.indoption[k.ord - 1] & 1) = 1 THEN ' DESC' ELSE '' END
					FROM unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
					ORDER BY k.ord
				), ','),
				COALESCE(pg_get_expr(ix.indpred, ix.indrelid), '')
			FROM pg_index ix
			JOIN pg_class t ON t.oid = ix.indrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace
			WHERE n.nspname = 'public'
			  AND t.relname <> 'schema_version'
			  AND ix.indisunique
			  AND NOT ix.indisprimary
			ORDER BY t.relname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, cols, pred string
			if err := rows.Scan(&table, &cols, &pred); err != nil {
				t.Fatal(err)
			}
			result = append(result, fmt.Sprintf("%s:(%s)%s", table, cols, formatIndexWhereSuffix(pred)))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(result)
		return result
	}
	names := sqliteTableNames(t, ctx, store.db)
	for _, table := range names {
		type sqliteUniqueIdx struct {
			name    string
			partial bool
		}
		var uniqueIdxs []sqliteUniqueIdx
		func() {
			idxRows, err := store.db.QueryContext(ctx, `PRAGMA index_list("`+table+`")`)
			if err != nil {
				t.Fatal(err)
			}
			defer idxRows.Close()
			for idxRows.Next() {
				var seq, unique, partial int
				var name, origin string
				if err := idxRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
					t.Fatal(err)
				}
				if unique == 1 && (origin == "c" || origin == "u") {
					uniqueIdxs = append(uniqueIdxs, sqliteUniqueIdx{name: name, partial: partial == 1})
				}
			}
			if err := idxRows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
		for _, idx := range uniqueIdxs {
			cols := sqliteIndexColumns(t, ctx, store.db, idx.name)
			pred := sqliteIndexWhere(t, ctx, store.db, idx.name, idx.partial)
			result = append(
				result,
				fmt.Sprintf("%s:(%s)%s", table, strings.Join(cols, ","), formatIndexWhereSuffix(pred)),
			)
		}
	}
	sort.Strings(result)
	return result
}

func sqliteIndexWhere(t *testing.T, ctx context.Context, db *sql.DB, idxName string, partial bool) string {
	t.Helper()
	if !partial {
		return ""
	}
	var rawSQL sql.NullString
	if err := db.QueryRowContext(
		ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`,
		idxName,
	).Scan(&rawSQL); err != nil {
		t.Fatalf("read sqlite_master sql for index %q: %v", idxName, err)
	}
	normalized := strings.Join(strings.Fields(strings.TrimSpace(rawSQL.String)), " ")
	m := sqlCreateIndexRe.FindStringSubmatch(normalized)
	if m == nil || strings.TrimSpace(m[5]) == "" {
		t.Fatalf("partial sqlite index %q missing WHERE clause in sql=%q", idxName, rawSQL.String)
	}
	return m[5]
}

func sqliteIndexColumns(t *testing.T, ctx context.Context, db *sql.DB, idxName string) []string {
	t.Helper()
	infoRows, err := db.QueryContext(ctx, `PRAGMA index_xinfo("`+idxName+`")`)
	if err != nil {
		t.Fatal(err)
	}
	defer infoRows.Close()
	var cols []string
	for infoRows.Next() {
		var seqno, cid, desc, key int
		var colName sql.NullString
		var coll string
		if err := infoRows.Scan(&seqno, &cid, &colName, &desc, &coll, &key); err != nil {
			t.Fatal(err)
		}
		if key == 0 || !colName.Valid {
			continue
		}
		if desc == 1 {
			cols = append(cols, colName.String+" DESC")
		} else {
			cols = append(cols, colName.String)
		}
	}
	if err := infoRows.Err(); err != nil {
		t.Fatal(err)
	}
	return cols
}

func schemaIndexes(t *testing.T, store *Store) []string {
	t.Helper()
	ctx := context.Background()
	var result []string
	if store.dialect == "postgres" {
		rows, err := store.db.QueryContext(ctx, `
			SELECT t.relname, i.relname, ix.indisunique,
				array_to_string(array(
					SELECT a.attname || CASE WHEN (ix.indoption[k.ord - 1] & 1) = 1 THEN ' DESC' ELSE '' END
					FROM unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum
					ORDER BY k.ord
				), ','),
				COALESCE(pg_get_expr(ix.indpred, ix.indrelid), '')
			FROM pg_index ix
			JOIN pg_class t ON t.oid = ix.indrelid
			JOIN pg_class i ON i.oid = ix.indexrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace
			LEFT JOIN pg_constraint c ON c.conindid = ix.indexrelid
			WHERE n.nspname = 'public'
			  AND t.relname <> 'schema_version'
			  AND NOT ix.indisprimary
			  AND c.oid IS NULL
			ORDER BY t.relname, i.relname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, name, cols, pred string
			var unique bool
			if err := rows.Scan(&table, &name, &unique, &cols, &pred); err != nil {
				t.Fatal(err)
			}
			result = append(
				result,
				fmt.Sprintf("%s.%s:unique=%t(%s)%s", table, name, unique, cols, formatIndexWhereSuffix(pred)),
			)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(result)
		return result
	}
	names := sqliteTableNames(t, ctx, store.db)
	for _, table := range names {
		type sqliteIndex struct {
			name    string
			unique  bool
			partial bool
		}
		var indexes []sqliteIndex
		func() {
			idxRows, err := store.db.QueryContext(ctx, `PRAGMA index_list("`+table+`")`)
			if err != nil {
				t.Fatal(err)
			}
			defer idxRows.Close()
			for idxRows.Next() {
				var seq, unique, partial int
				var name, origin string
				if err := idxRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
					t.Fatal(err)
				}
				if origin != "c" {
					continue
				}
				indexes = append(indexes, sqliteIndex{name: name, unique: unique == 1, partial: partial == 1})
			}
			if err := idxRows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
		for _, idx := range indexes {
			cols := sqliteIndexColumns(t, ctx, store.db, idx.name)
			pred := sqliteIndexWhere(t, ctx, store.db, idx.name, idx.partial)
			result = append(
				result,
				fmt.Sprintf(
					"%s.%s:unique=%t(%s)%s",
					table,
					idx.name,
					idx.unique,
					strings.Join(cols, ","),
					formatIndexWhereSuffix(pred),
				),
			)
		}
	}
	sort.Strings(result)
	return result
}

func schemaForeignKeys(t *testing.T, store *Store) []string {
	t.Helper()
	ctx := context.Background()
	var result []string
	if store.dialect == "postgres" {
		rows, err := store.db.QueryContext(ctx, `
			SELECT
				src.relname,
				sa.attname,
				dst.relname,
				da.attname,
				CASE c.confdeltype
					WHEN 'a' THEN 'NO ACTION'
					WHEN 'r' THEN 'RESTRICT'
					WHEN 'c' THEN 'CASCADE'
					WHEN 'n' THEN 'SET NULL'
					WHEN 'd' THEN 'SET DEFAULT'
					ELSE c.confdeltype::text
				END
			FROM pg_constraint c
			JOIN pg_class src ON src.oid = c.conrelid
			JOIN pg_namespace n ON n.oid = src.relnamespace
			JOIN pg_class dst ON dst.oid = c.confrelid
			JOIN LATERAL unnest(c.conkey, c.confkey) AS cols(src_att, dst_att) ON TRUE
			JOIN pg_attribute sa ON sa.attrelid = src.oid AND sa.attnum = cols.src_att
			JOIN pg_attribute da ON da.attrelid = dst.oid AND da.attnum = cols.dst_att
			WHERE c.contype = 'f' AND n.nspname = 'public' AND src.relname <> 'schema_version'
			ORDER BY src.relname, sa.attname`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var srcTable, srcCol, dstTable, dstCol, onDelete string
			if err := rows.Scan(&srcTable, &srcCol, &dstTable, &dstCol, &onDelete); err != nil {
				t.Fatal(err)
			}
			result = append(result, fmt.Sprintf("%s.%s->%s.%s:%s", srcTable, srcCol, dstTable, dstCol, onDelete))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(result)
		return result
	}
	names := sqliteTableNames(t, ctx, store.db)
	for _, table := range names {
		func() {
			fkRows, err := store.db.QueryContext(ctx, `PRAGMA foreign_key_list("`+table+`")`)
			if err != nil {
				t.Fatal(err)
			}
			defer fkRows.Close()
			for fkRows.Next() {
				var id, seq int
				var refTable, fromCol, toCol, onUpdate, onDelete, match string
				if err := fkRows.Scan(
					&id,
					&seq,
					&refTable,
					&fromCol,
					&toCol,
					&onUpdate,
					&onDelete,
					&match,
				); err != nil {
					t.Fatal(err)
				}
				result = append(
					result,
					fmt.Sprintf("%s.%s->%s.%s:%s", table, fromCol, refTable, toCol, strings.ToUpper(onDelete)),
				)
			}
			if err := fkRows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
	}
	sort.Strings(result)
	return result
}

func canonicalColumnType(dialectName, raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if dialectName == "postgres" {
		switch normalized {
		case "integer", "bigint", "smallint":
			return "int"
		case "text", "character varying":
			return "text"
		case "boolean":
			return "bool"
		case "timestamp with time zone", "timestamp without time zone":
			return "timestamp"
		case "jsonb", "json":
			return "json"
		case "bytea":
			return "bytes"
		case "double precision", "real":
			return "float"
		default:
			return normalized
		}
	}
	switch normalized {
	case "integer", "int", "bigint":
		return "int"
	case "text":
		return "text"
	case "boolean", "bool":
		return "bool"
	case "timestamp", "datetime":
		return "timestamp"
	case "json":
		return "json"
	case "blob":
		return "bytes"
	case "real", "double":
		return "float"
	default:
		return normalized
	}
}

func normalizeColumnDefault(raw sql.NullString) string {
	if !raw.Valid {
		return ""
	}
	val := strings.TrimSpace(raw.String)
	if idx := strings.Index(val, "::"); idx != -1 {
		val = strings.TrimSpace(val[:idx])
	}
	switch strings.ToLower(val) {
	case "true":
		return "true"
	case "false":
		return "false"
	default:
		return val
	}
}

func schemaColumns(t *testing.T, store *Store) []string {
	t.Helper()
	ctx := context.Background()
	var result []string
	if store.dialect == "postgres" {
		rows, err := store.db.QueryContext(ctx, `
			SELECT table_name, column_name, data_type, is_nullable, column_default
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name <> 'schema_version'
			ORDER BY table_name, ordinal_position`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, column, dataType, nullable string
			var colDefault sql.NullString
			if err := rows.Scan(&table, &column, &dataType, &nullable, &colDefault); err != nil {
				t.Fatal(err)
			}
			result = append(
				result,
				fmt.Sprintf(
					"%s.%s:%s:null=%t:def=%s",
					table,
					column,
					canonicalColumnType("postgres", dataType),
					nullable == "YES",
					normalizeColumnDefault(colDefault),
				),
			)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(result)
		return result
	}
	names := sqliteTableNames(t, ctx, store.db)
	for _, table := range names {
		func() {
			rows, err := store.db.QueryContext(ctx, `PRAGMA table_info("`+table+`")`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var cid, notNull, pk int
				var name, typ string
				var defaultValue sql.NullString
				if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
					t.Fatal(err)
				}
				result = append(
					result,
					fmt.Sprintf(
						"%s.%s:%s:null=%t:def=%s",
						table,
						name,
						canonicalColumnType("sqlite", typ),
						notNull == 0 && pk == 0,
						normalizeColumnDefault(defaultValue),
					),
				)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}()
	}
	sort.Strings(result)
	return result
}

func assertSchemaCRUD(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 7, 17, 12, 34, 56, 123456000, time.UTC)
	p, err := store.client.Project.Create().SetName("Schema smoke").SetSlug("schema-smoke").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.client.NotificationChannel.Create().
		SetProjectID(p.ID).
		SetType("webhook").
		SetName("schema-webhook").
		SetConfig(map[string]any{"url": "https://example.invalid/hook"}).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.client.AlertRule.Create().
		SetProjectID(p.ID).
		SetName("schema-rule").
		SetExpr("up == 0").
		SetLabels(map[string]string{"team": "core"}).
		SetAnnotations(map[string]string{"summary": "down"}).
		AddChannelIDs(channel.ID).
		Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.AlertEvent.Create().
		SetRuleID(rule.ID).
		SetFingerprint("schema-event").
		SetStatus("firing").
		SetLabels(map[string]string{"a": "b"}).
		SetAnnotations(map[string]string{}).
		SetStartsAt(now).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.Silence.Create().
		SetProjectID(p.ID).
		SetMatchers([]map[string]string{{"name": "service", "value": "api"}}).
		SetStartsAt(now).
		SetEndsAt(now.Add(time.Hour)).
		SetCreator("test").
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.InhibitionRule.Create().
		SetProjectID(p.ID).
		SetSourceMatchers([]map[string]string{{"name": "severity", "value": "critical"}}).
		SetTargetMatchers([]map[string]string{{"name": "severity", "value": "warning"}}).
		SetEqualLabels([]string{"service"}).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.ProjectAlertConfig.Create().
		SetProjectID(p.ID).
		AddChannelIDs(channel.ID).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.ScrapeTarget.Create().
		SetProjectID(p.ID).
		SetName("schema-target").
		SetURL("http://127.0.0.1:9090/metrics").
		SetLabels(map[string]string{"env": "test"}).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.SourceMapArtifact.Create().
		SetProjectID(p.ID).
		SetRelease("v1").
		SetFilename("app.js").
		SetSize(12).
		SetSha256(strings.Repeat("a", 64)).
		SetCreatedAt(now).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.client.ProfileMeta.Create().
		SetProjectID(p.ID).
		SetUploadID(strings.Repeat("b", 32)).
		SetPayloadSha256(strings.Repeat("c", 64)).
		SetService("api").
		SetType("cpu").
		SetStart(now).
		SetEnd(now.Add(time.Minute)).
		SetSize(42).
		SetBlobKey("schema-profile").
		SetLabels(map[string]string{"node": "one"}).
		Save(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplaySession(
		ctx,
		p.ID,
		"schema-session",
		now,
		now,
		1,
		10,
		false,
		"v1",
		"https://example.invalid",
	); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplaySession(
		ctx,
		p.ID,
		"schema-session",
		now.Add(time.Second),
		now.Add(time.Second),
		2,
		20,
		true,
		"",
		"",
	); err != nil {
		t.Fatal(err)
	}
	replay, err := store.GetReplaySession(ctx, p.ID, "schema-session")
	if err != nil || replay.SegmentCount != 2 || !replay.HasError {
		t.Fatalf("replay upsert row=%#v err=%v", replay, err)
	}
	if _, err := store.UpsertReplaySegment(ctx, ReplaySegmentInput{
		ProjectID:     p.ID,
		SessionID:     "schema-seg-session",
		Seq:           0,
		StartedAt:     now,
		LastSeenAt:    now.Add(time.Second),
		EventCount:    3,
		SizeBytes:     64,
		PayloadSHA256: strings.Repeat("d", 64),
		MarkersJSON:   `[{"type":"error","time":1}]`,
		HasError:      true,
		Release:       "v1",
		PageURL:       "https://example.invalid/checkout",
		MaxSegments:   200,
		MaxBytes:      50 << 20,
	}); err != nil {
		t.Fatal(err)
	}
	segs, err := store.ListReplaySegments(ctx, p.ID, "schema-seg-session", 10)
	if err != nil || len(segs) != 1 || segs[0].Seq != 0 || !segs[0].StartedAt.Equal(now) {
		t.Fatalf("replay segment CRUD rows=%#v err=%v", segs, err)
	}
	if err := store.RecordNotificationDelivery(ctx, channel.ID, rule.ID, "sent", "", 1); err != nil {
		t.Fatal(err)
	}
	if releases, err := store.ListExpiredSourceMapReleases(
		ctx,
		now.Add(time.Second),
		10,
	); err != nil ||
		len(releases) != 1 {
		t.Fatalf("retention query releases=%v err=%v", releases, err)
	}
	readRule, err := store.client.AlertRule.Get(ctx, rule.ID)
	if err != nil || readRule.Labels["team"] != "core" {
		t.Fatalf("JSON round trip rule=%#v err=%v", readRule, err)
	}
	profile, err := store.client.ProfileMeta.Query().Where(profilemeta.BlobKeyEQ("schema-profile")).Only(ctx)
	if err != nil || !profile.Start.Equal(now) {
		t.Fatalf("timestamp round trip profile=%#v err=%v", profile, err)
	}
	schemaUser, err := store.CreateUser(ctx, "schema-user", "password", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, p.ID, schemaUser.ID, ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateScopedUserAPIToken(
		ctx,
		schemaUser.ID,
		"schema-scoped-token",
		TokenScopeSelectedProjects,
		[]int{p.ID},
	); err != nil {
		t.Fatal(err)
	}
}

func allEntSchemas(t *testing.T) map[string]ent.Interface {
	t.Helper()
	schemas := map[string]ent.Interface{
		"AIAgent":                dbschema.AIAgent{},
		"AIAgentToken":           dbschema.AIAgentToken{},
		"AISetting":              dbschema.AISetting{},
		"AlertEvent":             dbschema.AlertEvent{},
		"AlertRule":              dbschema.AlertRule{},
		"AuditEvent":             dbschema.AuditEvent{},
		"InhibitionRule":         dbschema.InhibitionRule{},
		"Issue":                  dbschema.Issue{},
		"IssueAIAttempt":         dbschema.IssueAIAttempt{},
		"IssueAIAttemptEvent":    dbschema.IssueAIAttemptEvent{},
		"IssueAIContextSnapshot": dbschema.IssueAIContextSnapshot{},
		"IssueAIJob":             dbschema.IssueAIJob{},
		"IssueAIJobRequest":      dbschema.IssueAIJobRequest{},
		"IssueLifecycleEvent":    dbschema.IssueLifecycleEvent{},
		"NotificationChannel":    dbschema.NotificationChannel{},
		"PlatformKeyFingerprint": dbschema.PlatformKeyFingerprint{},
		"ProfileMeta":            dbschema.ProfileMeta{},
		"Project":                dbschema.Project{},
		"ProjectAIConfig":        dbschema.ProjectAIConfig{},
		"ProjectAlertConfig":     dbschema.ProjectAlertConfig{},
		"ProjectAPIToken":        dbschema.ProjectAPIToken{},
		"ProjectMember":          dbschema.ProjectMember{},
		"ReplaySegment":          dbschema.ReplaySegment{},
		"ReplaySession":          dbschema.ReplaySession{},
		"ScrapeTarget":           dbschema.ScrapeTarget{},
		"Session":                dbschema.Session{},
		"Silence":                dbschema.Silence{},
		"SourceMapArtifact":      dbschema.SourceMapArtifact{},
		"SourceMapUploadToken":   dbschema.SourceMapUploadToken{},
		"TelemetryInbox":         dbschema.TelemetryInbox{},
		"TelemetryInboxState":    dbschema.TelemetryInboxState{},
		"User":                   dbschema.User{},
		"UserAPIToken":           dbschema.UserAPIToken{},
		"UserAPITokenProject":    dbschema.UserAPITokenProject{},
	}

	// Guard against new Ent schemas being added without updating this registry.
	schemaFiles, err := filepath.Glob(filepath.Join("..", "db", "schema", "*.go"))
	if err != nil {
		t.Fatalf("glob internal/db/schema: %v", err)
	}
	fset := token.NewFileSet()
	discovered := make(map[string]bool)
	for _, path := range schemaFiles {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", path, parseErr)
		}
		for _, decl := range file.Decls {
			genDecl, ok := decl.(*ast.GenDecl)
			if !ok || genDecl.Tok != token.TYPE {
				continue
			}
			for _, spec := range genDecl.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, f := range st.Fields.List {
					if len(f.Names) != 0 {
						continue
					}
					sel, ok := f.Type.(*ast.SelectorExpr)
					if ok && sel.Sel.Name == "Schema" {
						discovered[ts.Name.Name] = true
					}
				}
			}
		}
	}
	for name := range discovered {
		if _, ok := schemas[name]; !ok {
			t.Fatalf("Ent schema %q in internal/db/schema is missing from allEntSchemas registry", name)
		}
	}
	return schemas
}

func entSchemaTableName(typeName string, s ent.Interface) string {
	for _, ann := range s.Annotations() {
		switch a := ann.(type) {
		case entsql.Annotation:
			if a.Table != "" {
				return a.Table
			}
		case *entsql.Annotation:
			if a != nil && a.Table != "" {
				return a.Table
			}
		}
	}
	// Fallback table names matching Ent default pluralization for schemas
	// without an explicit entsql.Annotation{Table: ...}.
	switch typeName {
	case "AISetting":
		return "ai_settings"
	case "Issue":
		return "issues"
	default:
		return strings.ToLower(typeName) + "s"
	}
}

func TestEntSchemaPartialIndexesMatchBaselines(t *testing.T) {
	entPartials := make([]string, 0)
	for typeName, s := range allEntSchemas(t) {
		table := entSchemaTableName(typeName, s)
		for _, idx := range s.Indexes() {
			desc := idx.Descriptor()
			var where string
			var descCols map[string]bool
			for _, ann := range desc.Annotations {
				switch a := ann.(type) {
				case entsql.IndexAnnotation:
					if a.Where != "" {
						where = a.Where
					}
					if len(a.DescColumns) > 0 {
						descCols = a.DescColumns
					}
				case *entsql.IndexAnnotation:
					if a == nil {
						continue
					}
					if a.Where != "" {
						where = a.Where
					}
					if len(a.DescColumns) > 0 {
						descCols = a.DescColumns
					}
				}
			}
			if strings.TrimSpace(where) == "" {
				continue
			}
			cols := make([]string, len(desc.Fields))
			for i, col := range desc.Fields {
				if descCols[col] {
					cols[i] = strings.ToLower(col) + " desc"
				} else {
					cols[i] = strings.ToLower(col)
				}
			}
			entPartials = append(
				entPartials,
				fmt.Sprintf(
					"%s.%s:unique=%t(%s)%s",
					table,
					strings.ToLower(desc.StorageKey),
					desc.Unique,
					strings.Join(cols, ", "),
					formatIndexWhereSuffix(where),
				),
			)
		}
	}
	sort.Strings(entPartials)
	if len(entPartials) == 0 {
		t.Fatal("expected at least one partial index in Ent schemas")
	}

	extractBaselinePartials := func(path string) []string {
		raw, err := migrationFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var out []string
		for _, stmt := range strings.Split(string(raw), ";") {
			normalized := strings.Join(strings.Fields(strings.TrimSpace(stmt)), " ")
			if normalized == "" {
				continue
			}
			m := sqlCreateIndexRe.FindStringSubmatch(normalized)
			if m == nil || strings.TrimSpace(m[5]) == "" {
				continue
			}
			unique := strings.TrimSpace(m[1]) != ""
			cols := strings.ReplaceAll(strings.ToLower(m[4]), `"`, "")
			cols = strings.Join(strings.Fields(cols), " ")
			out = append(
				out,
				fmt.Sprintf(
					"%s.%s:unique=%t(%s)%s",
					strings.ToLower(m[3]),
					strings.ToLower(m[2]),
					unique,
					cols,
					formatIndexWhereSuffix(m[5]),
				),
			)
		}
		sort.Strings(out)
		return out
	}

	sqlitePartials := extractBaselinePartials("migrations/001_baseline.sql")
	pgPartials := extractBaselinePartials("migrations/postgres/001_baseline.sql")

	if !reflect.DeepEqual(entPartials, sqlitePartials) {
		t.Fatalf("partial indexes differ between Ent schema and SQLite baseline:\nent:    %v\nsqlite: %v",
			entPartials, sqlitePartials)
	}
	if !reflect.DeepEqual(entPartials, pgPartials) {
		t.Fatalf("partial indexes differ between Ent schema and PostgreSQL baseline:\nent:      %v\npostgres: %v",
			entPartials, pgPartials)
	}
}

func extractTableBody(t *testing.T, sqlText, table string) string {
	t.Helper()
	for _, stmt := range strings.Split(sqlText, ";") {
		normalized := strings.Join(strings.Fields(strings.TrimSpace(stmt)), " ")
		m := sqlCreateTableRe.FindStringSubmatch(normalized)
		if m != nil && strings.EqualFold(m[1], table) {
			return normalized
		}
	}
	t.Fatalf("CREATE TABLE %s not found in baseline", table)
	return ""
}

func extractBaselineEnumCheckValues(t *testing.T, sqlText, table, column string) []string {
	t.Helper()
	body := extractTableBody(t, sqlText, table)
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(column) + `\s+IN\s*\(([^)]+)\)`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("CHECK (%s IN (...)) not found in table %s", column, table)
	}
	parts := strings.Split(m[1], ",")
	vals := make([]string, 0, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		v = strings.TrimPrefix(v, "'")
		v = strings.TrimSuffix(v, "'")
		vals = append(vals, v)
	}
	return vals
}

func extractEntEnumValues(t *testing.T, s ent.Interface, fieldName string) []string {
	t.Helper()
	for _, f := range s.Fields() {
		desc := f.Descriptor()
		if desc.Name == fieldName {
			vals := make([]string, 0, len(desc.Enums))
			for _, e := range desc.Enums {
				vals = append(vals, e.V)
			}
			return vals
		}
	}
	t.Fatalf("field %q not found on Ent schema %T", fieldName, s)
	return nil
}

func stringSlice[T ~string](in []T) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = string(v)
	}
	return out
}

func TestIssueAIEnumConstraintsMatchSourceOfTruth(t *testing.T) {
	sqliteRaw, err := migrationFiles.ReadFile("migrations/001_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	pgRaw, err := migrationFiles.ReadFile("migrations/postgres/001_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name      string
		table     string
		column    string
		schema    ent.Interface
		canonical []string
		validate  func(string) error
	}{
		{
			name:      "issue_ai_jobs.trigger",
			table:     "issue_ai_jobs",
			column:    "trigger",
			schema:    dbschema.IssueAIJob{},
			canonical: stringSlice(AllIssueAIJobTriggers()),
			validate:  func(v string) error { return issueaijob.TriggerValidator(issueaijob.Trigger(v)) },
		},
		{
			name:      "issue_ai_jobs.status",
			table:     "issue_ai_jobs",
			column:    "status",
			schema:    dbschema.IssueAIJob{},
			canonical: stringSlice(AllIssueAIJobStatuses()),
			validate:  func(v string) error { return issueaijob.StatusValidator(issueaijob.Status(v)) },
		},
		{
			name:      "issue_ai_jobs.completion_notice_state",
			table:     "issue_ai_jobs",
			column:    "completion_notice_state",
			schema:    dbschema.IssueAIJob{},
			canonical: stringSlice(AllIssueAICompletionNoticeStates()),
			validate: func(v string) error {
				return issueaijob.CompletionNoticeStateValidator(issueaijob.CompletionNoticeState(v))
			},
		},
		{
			name:      "issue_ai_attempts.status",
			table:     "issue_ai_attempts",
			column:    "status",
			schema:    dbschema.IssueAIAttempt{},
			canonical: stringSlice(AllIssueAIAttemptStatuses()),
			validate:  func(v string) error { return issueaiattempt.StatusValidator(issueaiattempt.Status(v)) },
		},
		{
			name:      "issue_ai_attempt_events.kind",
			table:     "issue_ai_attempt_events",
			column:    "kind",
			schema:    dbschema.IssueAIAttemptEvent{},
			canonical: stringSlice(AllIssueAIAttemptEventKinds()),
			validate:  func(v string) error { return issueaiattemptevent.KindValidator(issueaiattemptevent.Kind(v)) },
		},
		{
			name:      "ai_agents.mode",
			table:     "ai_agents",
			column:    "mode",
			schema:    dbschema.AIAgent{},
			canonical: stringSlice(AllAIAgentModes()),
			validate:  func(v string) error { return aiagent.ModeValidator(aiagent.Mode(v)) },
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			entVals := extractEntEnumValues(t, tc.schema, tc.column)
			if !reflect.DeepEqual(entVals, tc.canonical) {
				t.Fatalf("Ent schema enum %s = %v, want %v", tc.name, entVals, tc.canonical)
			}
			sqliteVals := extractBaselineEnumCheckValues(t, string(sqliteRaw), tc.table, tc.column)
			if !reflect.DeepEqual(sqliteVals, tc.canonical) {
				t.Fatalf("SQLite baseline CHECK %s = %v, want %v", tc.name, sqliteVals, tc.canonical)
			}
			pgVals := extractBaselineEnumCheckValues(t, string(pgRaw), tc.table, tc.column)
			if !reflect.DeepEqual(pgVals, tc.canonical) {
				t.Fatalf("PostgreSQL baseline CHECK %s = %v, want %v", tc.name, pgVals, tc.canonical)
			}
			for _, v := range tc.canonical {
				if err := tc.validate(v); err != nil {
					t.Fatalf("Ent validator rejected canonical value %q for %s: %v", v, tc.name, err)
				}
			}
			if err := tc.validate("__unknown_enum_value__"); err == nil {
				t.Fatalf("Ent validator unexpectedly accepted unknown value for %s", tc.name)
			}
		})
	}
}

func TestPostgresIssueAIColumnTypesMatchEntSchema(t *testing.T) {
	if postgresAdminURL == "" {
		t.Skip("set LO_TEST_PG=1 to verify PostgreSQL Issue AI column types against Ent schema")
	}
	store := newPostgresTestStore(t)

	// Derive expected PostgreSQL types for time and 64-bit integer columns
	// directly from the Ent schemas touched by Issue AI so there is a single
	// source of truth and PostgreSQL baseline drift (e.g. TIMESTAMP instead of
	// TIMESTAMPTZ, or INTEGER instead of BIGINT) fails loudly.
	schemas := allEntSchemas(t)
	targetNames := []string{
		"AIAgent",
		"AIAgentToken",
		"AISetting",
		"Issue",
		"IssueAIAttempt",
		"IssueAIAttemptEvent",
		"IssueAIContextSnapshot",
		"IssueAIJob",
		"IssueAIJobRequest",
		"ProjectAIConfig",
	}

	type colKey struct {
		table  string
		column string
	}
	wantTypes := make(map[colKey]string)
	targetTables := make(map[string]bool, len(targetNames))
	for _, typeName := range targetNames {
		s, ok := schemas[typeName]
		if !ok {
			t.Fatalf("missing Ent schema %q in allEntSchemas", typeName)
		}
		table := entSchemaTableName(typeName, s)
		targetTables[table] = true
		for _, f := range s.Fields() {
			desc := f.Descriptor()
			if desc.Info == nil {
				continue
			}
			switch desc.Info.Type {
			case field.TypeTime:
				wantTypes[colKey{table: table, column: desc.Name}] = "timestamp with time zone"
			case field.TypeInt64:
				wantTypes[colKey{table: table, column: desc.Name}] = "bigint"
			}
		}
	}
	if len(wantTypes) == 0 {
		t.Fatal("expected non-empty derived PostgreSQL type expectations from Ent schemas")
	}

	rows, err := store.db.QueryContext(context.Background(), `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	gotTypes := make(map[colKey]string)
	for rows.Next() {
		var table, column, dataType string
		if err := rows.Scan(&table, &column, &dataType); err != nil {
			t.Fatal(err)
		}
		if targetTables[table] {
			gotTypes[colKey{table: table, column: column}] = strings.ToLower(strings.TrimSpace(dataType))
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	keys := make([]colKey, 0, len(wantTypes))
	for k := range wantTypes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].table != keys[j].table {
			return keys[i].table < keys[j].table
		}
		return keys[i].column < keys[j].column
	})
	for _, k := range keys {
		got, ok := gotTypes[k]
		if !ok {
			t.Fatalf("PostgreSQL table %s missing column %s declared in Ent schema", k.table, k.column)
		}
		if got != wantTypes[k] {
			t.Fatalf("PostgreSQL %s.%s data_type = %q, want %q (per Ent schema)", k.table, k.column, got, wantTypes[k])
		}
	}
}
