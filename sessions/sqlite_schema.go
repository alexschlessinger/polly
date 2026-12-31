package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
)

func (s *SQLiteStore) configureAndMigrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open SQLite connection: %w", err)
	}
	defer conn.Close()

	var quickCheck string
	if err := conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&quickCheck); err != nil {
		return fmt.Errorf("check session database: %w", err)
	}
	if quickCheck != "ok" {
		return fmt.Errorf("session database integrity check failed: %s", quickCheck)
	}

	// Every would-be migrator configures auto-vacuum before competing for the
	// schema write lock. Whichever connection wins therefore configures the
	// empty database before creating its first table. On existing databases this
	// is a no-op unless a VACUUM is run, so validation below still rejects an
	// incompatible setting.
	if s.mode == ModeDisk {
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return fmt.Errorf("configure incremental auto-vacuum: %w", err)
		}
	}
	if err := configureJournal(ctx, conn, s.mode); err != nil {
		return err
	}
	if err := migrateSchema(ctx, conn); err != nil {
		return err
	}

	if err := validateSchema(ctx, conn); err != nil {
		return err
	}
	// foreign_key_check reports one row per violation; a clean database has none.
	var violation [4]any
	switch err := conn.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&violation[0], &violation[1], &violation[2], &violation[3]); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("check session database foreign keys: %w", err)
	default:
		return fmt.Errorf("session database contains foreign-key violations")
	}
	if s.mode == ModeDisk {
		var autoVacuum int
		if err := conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
			return fmt.Errorf("read session database auto-vacuum mode: %w", err)
		}
		if autoVacuum != 2 {
			return fmt.Errorf("session database auto-vacuum mode is %d, want incremental", autoVacuum)
		}
	}
	return nil
}

func migrateSchema(ctx context.Context, conn *sql.Conn) error {
	err := runTransaction(ctx, conn, "BEGIN IMMEDIATE", func() error {
		var version int
		if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read version: %w", err)
		}
		if version > schemaVersion {
			return fmt.Errorf("database version %d is newer than supported version %d", version, schemaVersion)
		}
		if version == 0 {
			var tableCount int
			if err := conn.QueryRowContext(ctx, `
				SELECT count(*) FROM sqlite_master
				WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tableCount); err != nil {
				return fmt.Errorf("inspect unversioned database: %w", err)
			}
			if tableCount != 0 {
				return fmt.Errorf("refusing unrecognized unversioned database")
			}
		}
		// schemaMigrations[n] upgrades a version-n database to version n+1;
		// the loop records and names each step so no step can mis-number
		// itself.
		for ; version < schemaVersion; version++ {
			if err := schemaMigrations[version](ctx, conn); err != nil {
				return fmt.Errorf("apply v%d: %w", version+1, err)
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
				return fmt.Errorf("record version %d: %w", version+1, err)
			}
		}
		if err := execAll(ctx, conn, unversionedSchema...); err != nil {
			return fmt.Errorf("create unversioned schema: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("session schema migration: %w", err)
	}
	return nil
}

// unversionedSchema is created on every open instead of by a migration.
// Older binaries validate only the tables and indexes they name, so they
// tolerate these, while a version bump would stop them opening a shared
// database.
var unversionedSchema = []string{
	// A linked conversation can own its own swarm. Its parent_id still
	// describes the conversation tree.
	`CREATE TABLE IF NOT EXISTS swarm_roots (
		session_id BLOB PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE
	) STRICT, WITHOUT ROWID`,
	// swarm_members' primary key leads with the parent, so pinning checks
	// and the cascade from a deleted session otherwise scan the table.
	`CREATE INDEX IF NOT EXISTS swarm_members_member_idx ON swarm_members(member_id)`,
	// The place up to which the database holds the updates of one owner of
	// the update log, written with the checkpoint that brought it there.
	`CREATE TABLE IF NOT EXISTS update_log_marks (
		owner BLOB PRIMARY KEY NOT NULL CHECK(length(owner) = 16),
		place INTEGER NOT NULL CHECK(place >= 0)
	) STRICT, WITHOUT ROWID`,
}

var schemaMigrations = [schemaVersion]func(context.Context, *sql.Conn) error{
	applySchemaV1, applySchemaV2, applySchemaV3, applySchemaV4, applySchemaV5, applySchemaV6, applySchemaV7, applySchemaV8, applySchemaV9, applySchemaV10, applySchemaV11, applySchemaV12,
}

// applySchemaV6 rebuilt session_reports to admit the paused status. Schema
// v9 drops the table, so there is nothing left to do.
func applySchemaV6(context.Context, *sql.Conn) error { return nil }

// applySchemaV8 indexes the artifact reference tables by digest. Their
// primary keys lead with the owner, so artifact garbage collection and the
// blob cascade otherwise scan both tables once per blob. Re-running on a
// database that has the indexes is harmless, as for v3, v4 and v7: tests
// rewind user_version on a migrated database to exercise the migrator.
func applySchemaV8(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE INDEX IF NOT EXISTS session_artifacts_digest_idx ON session_artifacts(digest)`,
		`CREATE INDEX IF NOT EXISTS swarm_artifacts_digest_idx ON swarm_artifacts(digest)`,
	)
}

// applySchemaV9 drops session_reports. A child's result travels as swarm mail
// and Metadata.SpawnOutcome, and nothing has posted a report since the launch
// paths were unified. Re-running is harmless.
func applySchemaV9(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn, `DROP TABLE IF EXISTS session_reports`)
}

// execAll runs statements in order and returns the first failure.
func execAll(ctx context.Context, conn *sql.Conn, statements ...string) error {
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func applySchemaV1(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE TABLE sessions (
			id BLOB PRIMARY KEY NOT NULL CHECK(length(id) = 16),
			name TEXT NOT NULL UNIQUE,
			retention TEXT NOT NULL CHECK(retention IN ('named','auto')),
			created_ns INTEGER NOT NULL,
			updated_ns INTEGER NOT NULL,
			ttl_ns INTEGER NOT NULL DEFAULT 0 CHECK(ttl_ns >= 0),
			ttl_explicit INTEGER NOT NULL DEFAULT 0 CHECK(ttl_explicit IN (0,1)),
			settings_json BLOB NOT NULL,
			next_sequence INTEGER NOT NULL DEFAULT 0 CHECK(next_sequence >= 0),
			has_turn INTEGER NOT NULL DEFAULT 0 CHECK(has_turn IN (0,1))
		) STRICT`,
		`CREATE INDEX sessions_updated_idx ON sessions(updated_ns DESC, name)`,
		`CREATE INDEX sessions_expiry_idx ON sessions(ttl_ns, updated_ns)`,
		`CREATE TABLE messages (
			session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			sequence INTEGER NOT NULL CHECK(sequence >= 0),
			payload_json BLOB NOT NULL,
			PRIMARY KEY(session_id, sequence)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE artifact_blobs (
			digest BLOB PRIMARY KEY NOT NULL CHECK(length(digest) = 32),
			byte_count INTEGER NOT NULL CHECK(byte_count >= 0),
			chunk_count INTEGER NOT NULL CHECK(chunk_count >= 0),
			created_ns INTEGER NOT NULL
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE artifact_chunks (
			digest BLOB NOT NULL REFERENCES artifact_blobs(digest) ON DELETE CASCADE,
			chunk_index INTEGER NOT NULL CHECK(chunk_index >= 0),
			data BLOB NOT NULL CHECK(length(data) <= 1048576),
			PRIMARY KEY(digest, chunk_index)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE session_artifacts (
			session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			digest BLOB NOT NULL REFERENCES artifact_blobs(digest) ON DELETE CASCADE,
			PRIMARY KEY(session_id, digest)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE session_leases (
			session_id BLOB PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			owner_token BLOB NOT NULL CHECK(length(owner_token) = 16),
			heartbeat_ns INTEGER NOT NULL,
			expires_ns INTEGER NOT NULL
		) STRICT, WITHOUT ROWID`,
	)
}

// legacySystemPromptDefaults are the pre-display-contract default system
// prompts that v1 databases stored verbatim, both in settings_json and as the
// seeded system row at sequence 0. Schema v2 strips both, so a resumed
// context reads as persona-less and the request-time display contract is the
// only contract the model sees.
var legacySystemPromptDefaults = []string{
	"Your output will be displayed in a unix terminal. Be terse, 512 characters max. Do not use markdown.",
	"Your output will be displayed in a unix tui. Be terse. Use markdown where it aids readability. Use code blocks where appropriate, including for markdown.",
}

func isLegacySystemPrompt(s string) bool {
	return slices.Contains(legacySystemPromptDefaults, s)
}

// applySchemaV2 rewrites data, not shape, so the v1 table specs still describe
// the tables: it strips the legacy default prompts (settings_json and the
// seeded sequence-0 system row, renumbering the rest of that session) and
// moves --add text imports from the "=== name ===" Content form into the
// text-part-with-FileName form the writer produces now.
func applySchemaV2(ctx context.Context, conn *sql.Conn) error {
	if err := stripLegacySystemPrompts(ctx, conn); err != nil {
		return err
	}
	return upgradeImportedTextFiles(ctx, conn)
}

// applySchemaV3 added session_reports, the mailbox for a child agent's reply.
// Schema v9 drops it, so a database below v3 skips creating it.
func applySchemaV3(context.Context, *sql.Conn) error { return nil }

// applySchemaV4 links a session to the one that spawned it by id: a parent
// renamed or deleted no longer leaves its children pointing at a name. The
// link is filled from the parent name each row's settings carried until now,
// where a session by that name exists. Re-running is harmless.
func applySchemaV4(ctx context.Context, conn *sql.Conn) error {
	var hasColumn int
	if err := conn.QueryRowContext(ctx,
		"SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'parent_id'").Scan(&hasColumn); err != nil {
		return err
	}
	if hasColumn == 0 {
		if _, err := conn.ExecContext(ctx,
			"ALTER TABLE sessions ADD COLUMN parent_id BLOB REFERENCES sessions(id) ON DELETE SET NULL"); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS sessions_parent_idx ON sessions(parent_id)"); err != nil {
		return err
	}
	type link struct {
		id     []byte
		parent string
	}
	var links []link
	err := queryEach(ctx, conn, "SELECT id, settings_json FROM sessions WHERE parent_id IS NULL", nil, func(rows *sql.Rows) error {
		var id, settings []byte
		if err := rows.Scan(&id, &settings); err != nil {
			return err
		}
		var metadata Metadata
		if err := json.Unmarshal(settings, &metadata); err != nil {
			return fmt.Errorf("decode metadata: %w", err)
		}
		if metadata.Parent != "" {
			links = append(links, link{id: id, parent: metadata.Parent})
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, l := range links {
		if _, err := conn.ExecContext(ctx,
			"UPDATE sessions SET parent_id = (SELECT id FROM sessions WHERE name = ?) WHERE id = ?", l.parent, l.id); err != nil {
			return err
		}
	}
	return nil
}

// stripLegacySystemPrompts blanks a legacy default in settings_json and drops
// the seeded system row that repeats it. Untouched rows stay byte-identical,
// updated_ns stays put (a migration is not a use), and the gap left by the
// dropped row is closed because GetHistory requires contiguous sequences
// that account for next_sequence.
func stripLegacySystemPrompts(ctx context.Context, conn *sql.Conn) error {
	type settingsRow struct {
		id       []byte
		settings []byte
	}
	var rewrites []settingsRow
	err := queryEach(ctx, conn, "SELECT id, settings_json FROM sessions", nil, func(rows *sql.Rows) error {
		var id, raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		// Decode through Metadata, the blob's own codec, so every other
		// field round-trips unchanged.
		var metadata Metadata
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return fmt.Errorf("decode session settings: %w", err)
		}
		if !isLegacySystemPrompt(metadata.SystemPrompt) {
			return nil
		}
		metadata.SystemPrompt = ""
		settings, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		rewrites = append(rewrites, settingsRow{id: id, settings: settings})
		return nil
	})
	if err != nil {
		return err
	}
	for _, row := range rewrites {
		if _, err := conn.ExecContext(ctx, "UPDATE sessions SET settings_json = ? WHERE id = ?", row.settings, row.id); err != nil {
			return err
		}
	}

	var stripped [][]byte
	err = queryEach(ctx, conn, "SELECT session_id, payload_json FROM messages WHERE sequence = 0", nil, func(rows *sql.Rows) error {
		var id, payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		var message messages.ChatMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			return fmt.Errorf("decode session message: %w", err)
		}
		if message.Role == messages.MessageRoleSystem && len(message.Parts) == 0 && isLegacySystemPrompt(message.Content) {
			stripped = append(stripped, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Renumbering moves every remaining row through a far-off range first,
	// so no intermediate step collides on the (session_id, sequence) key.
	const shift = int64(1) << 40
	for _, id := range stripped {
		for _, step := range []struct {
			sql  string
			args []any
		}{
			{"DELETE FROM messages WHERE session_id = ? AND sequence = 0", []any{id}},
			{"UPDATE messages SET sequence = sequence + ? WHERE session_id = ?", []any{shift, id}},
			{"UPDATE messages SET sequence = sequence - ? WHERE session_id = ?", []any{shift + 1, id}},
			{"UPDATE sessions SET next_sequence = next_sequence - 1 WHERE id = ?", []any{id}},
		} {
			if _, err := conn.ExecContext(ctx, step.sql, step.args...); err != nil {
				return err
			}
		}
	}
	return nil
}

// upgradeImportedTextFiles rewrites the v1 form of an --add text import, a
// context-import user message whose Content is "=== name ===\n<body>", into
// one text part carrying the same text plus FileName. The model-visible text
// is unchanged; the REPL can now show "[attached: name]" without parsing the
// header. Only rows flagged as context imports qualify, so a typed prompt
// that happens to start with the header is left alone.
func upgradeImportedTextFiles(ctx context.Context, conn *sql.Conn) error {
	type importRow struct {
		id       []byte
		sequence int64
		payload  []byte
	}
	var rewrites []importRow
	err := queryEach(ctx, conn, `SELECT session_id, sequence, payload_json FROM messages WHERE instr(payload_json, '"content":"=== ') > 0`, nil, func(rows *sql.Rows) error {
		var id, payload []byte
		var sequence int64
		if err := rows.Scan(&id, &sequence, &payload); err != nil {
			return err
		}
		var message messages.ChatMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			return fmt.Errorf("decode session message: %w", err)
		}
		name, ok := importedTextFileName(message)
		if !ok {
			return nil
		}
		message.Parts = []messages.ContentPart{{Type: "text", Text: message.Content, FileName: name}}
		message.Content = ""
		upgraded, err := json.Marshal(message)
		if err != nil {
			return err
		}
		rewrites = append(rewrites, importRow{id: id, sequence: sequence, payload: upgraded})
		return nil
	})
	if err != nil {
		return err
	}
	for _, row := range rewrites {
		if _, err := conn.ExecContext(ctx, "UPDATE messages SET payload_json = ? WHERE session_id = ? AND sequence = ?", row.payload, row.id, row.sequence); err != nil {
			return err
		}
	}
	return nil
}

// importedTextFileName reports the file name of a v1-form --add text import.
func importedTextFileName(msg messages.ChatMessage) (string, bool) {
	if msg.Role != messages.MessageRoleUser || len(msg.Parts) != 0 {
		return "", false
	}
	if imported, _ := msg.Metadata[messages.MetadataKeyContextImport].(bool); !imported {
		return "", false
	}
	if !strings.HasPrefix(msg.Content, "=== ") {
		return "", false
	}
	lineEnd := strings.IndexByte(msg.Content, '\n')
	if lineEnd < 8 {
		return "", false
	}
	header := msg.Content[:lineEnd]
	if !strings.HasSuffix(header, " ===") {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(header, "=== "), " ==="))
	return name, name != ""
}

type schemaColumnSpec struct {
	name       string
	typeName   string
	notNull    int
	primaryKey int
	defaultSQL string
}

type schemaTableSpec struct {
	columns      []schemaColumnSpec
	withoutRowID int
	requiredSQL  []string
}

// schemaTables describes the current shape of every table; the comments name
// the schema version that introduced a table or column.
var schemaTables = map[string]schemaTableSpec{
	"sessions": {
		columns: []schemaColumnSpec{
			{"id", "BLOB", 1, 1, ""}, {"name", "TEXT", 1, 0, ""},
			{"retention", "TEXT", 1, 0, ""}, {"created_ns", "INTEGER", 1, 0, ""},
			{"updated_ns", "INTEGER", 1, 0, ""}, {"ttl_ns", "INTEGER", 1, 0, "0"},
			{"ttl_explicit", "INTEGER", 1, 0, "0"}, {"settings_json", "BLOB", 1, 0, ""},
			{"next_sequence", "INTEGER", 1, 0, "0"}, {"has_turn", "INTEGER", 1, 0, "0"},
			{"parent_id", "BLOB", 0, 0, ""}, // added by schema v4
		},
		requiredSQL: []string{
			"check(length(id)=16)", "check(retentionin('named','auto'))", "check(ttl_ns>=0)",
			"check(ttl_explicitin(0,1))", "check(next_sequence>=0)", "check(has_turnin(0,1))",
		},
	},
	"messages": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"sequence", "INTEGER", 1, 2, ""},
			{"payload_json", "BLOB", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(sequence>=0)"},
	},
	"artifact_blobs": {
		columns: []schemaColumnSpec{
			{"digest", "BLOB", 1, 1, ""}, {"byte_count", "INTEGER", 1, 0, ""},
			{"chunk_count", "INTEGER", 1, 0, ""}, {"created_ns", "INTEGER", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL: []string{
			"check(length(digest)=32)", "check(byte_count>=0)", "check(chunk_count>=0)",
		},
	},
	"artifact_chunks": {
		columns: []schemaColumnSpec{
			{"digest", "BLOB", 1, 1, ""}, {"chunk_index", "INTEGER", 1, 2, ""},
			{"data", "BLOB", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(chunk_index>=0)", "check(length(data)<=1048576)"},
	},
	"session_artifacts": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"digest", "BLOB", 1, 2, ""},
		},
		withoutRowID: 1,
	},
	"session_leases": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"owner_token", "BLOB", 1, 0, ""},
			{"heartbeat_ns", "INTEGER", 1, 0, ""}, {"expires_ns", "INTEGER", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(length(owner_token)=16)"},
	},
	// schema v5
	"swarm_records":   {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"kind", "TEXT", 1, 2, ""}, {"id", "TEXT", 1, 3, ""}, {"payload_json", "BLOB", 1, 0, ""}}},
	"swarm_artifacts": {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"digest", "BLOB", 1, 2, ""}}},
	"swarm_members":   {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"member_id", "BLOB", 1, 2, ""}}},
	// schema v7
	"model_metadata_cache": {columns: []schemaColumnSpec{{"cache_key", "TEXT", 1, 1, ""}, {"payload", "BLOB", 1, 0, ""}}},
	// schema v12
	"session_plans": {
		columns:      []schemaColumnSpec{{"session_id", "BLOB", 1, 1, ""}, {"active", "INTEGER", 1, 0, ""}, {"path", "TEXT", 1, 0, ""}, {"accepted", "INTEGER", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(activein(0,1))", "check(length(path)>0)", "check(acceptedin(0,1))"},
	},
	"session_todos": {
		columns:      []schemaColumnSpec{{"session_id", "BLOB", 1, 1, ""}, {"number", "INTEGER", 1, 2, ""}, {"text", "TEXT", 1, 0, ""}, {"state", "TEXT", 1, 0, ""}, {"reason", "TEXT", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(number>0)", "check(length(text)>0)", "check(statein('pending','active','blocked','done'))", "check((state='blocked')=(length(reason)>0))"},
	},
	// unversioned
	"swarm_roots": {
		columns:      []schemaColumnSpec{{"session_id", "BLOB", 1, 1, ""}},
		withoutRowID: 1,
	},
	"update_log_marks": {
		columns:      []schemaColumnSpec{{"owner", "BLOB", 1, 1, ""}, {"place", "INTEGER", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(length(owner)=16)", "check(place>=0)"},
	},
}

func validateSchema(ctx context.Context, conn *sql.Conn) error {
	for table, spec := range schemaTables {
		if err := validateSchemaTable(ctx, conn, table, spec); err != nil {
			return fmt.Errorf("session database table %s: %w", table, err)
		}
	}
	for index, columns := range map[string][]string{
		"sessions_parent_idx":          {"parent_id"},
		"sessions_updated_idx":         {"updated_ns", "name"},
		"sessions_expiry_idx":          {"ttl_ns", "updated_ns"},
		"session_artifacts_digest_idx": {"digest"}, // schema v8
		"swarm_artifacts_digest_idx":   {"digest"}, // schema v8
		"swarm_members_member_idx":     {"member_id"},
	} {
		if err := requireIndexColumns(ctx, conn, index, columns); err != nil {
			return err
		}
	}
	if err := requireUniqueColumn(ctx, conn, "sessions", "name"); err != nil {
		return err
	}
	expectedForeignKeys := map[string]map[string]bool{
		"swarm_roots":       {"session_id>sessions.id:CASCADE": true},
		"swarm_records":     {"parent_id>sessions.id:CASCADE": true},
		"swarm_artifacts":   {"parent_id>sessions.id:CASCADE": true, "digest>artifact_blobs.digest:CASCADE": true},
		"swarm_members":     {"parent_id>sessions.id:CASCADE": true, "member_id>sessions.id:CASCADE": true},
		"messages":          {"session_id>sessions.id:CASCADE": true},
		"artifact_chunks":   {"digest>artifact_blobs.digest:CASCADE": true},
		"session_artifacts": {"session_id>sessions.id:CASCADE": true, "digest>artifact_blobs.digest:CASCADE": true},
		"sessions":          {"parent_id>sessions.id:SET NULL": true},
		"session_leases":    {"session_id>sessions.id:CASCADE": true},
		"session_plans":     {"session_id>sessions.id:CASCADE": true},
		"session_todos":     {"session_id>sessions.id:CASCADE": true},
	}
	for table, expected := range expectedForeignKeys {
		if err := validateForeignKeys(ctx, conn, table, expected); err != nil {
			return err
		}
	}
	return nil
}

func validateSchemaTable(ctx context.Context, conn *sql.Conn, table string, spec schemaTableSpec) error {
	var actual []schemaColumnSpec
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA table_info(%q)", table), nil, func(rows *sql.Rows) error {
		var cid int
		var column schemaColumnSpec
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &column.name, &column.typeName, &column.notNull, &defaultValue, &column.primaryKey); err != nil {
			return err
		}
		if cid != len(actual) {
			return fmt.Errorf("non-contiguous column IDs")
		}
		column.defaultSQL = defaultValue.String
		actual = append(actual, column)
		return nil
	})
	if err != nil {
		return err
	}
	if !slices.Equal(actual, spec.columns) {
		return fmt.Errorf("column shape differs: got %+v", actual)
	}
	var columnCount, withoutRowID, strict int
	if err := conn.QueryRowContext(ctx, `
		SELECT ncol,wr,strict FROM pragma_table_list
		WHERE schema='main' AND type='table' AND name=?`, table).Scan(&columnCount, &withoutRowID, &strict); err != nil {
		return err
	}
	if columnCount != len(spec.columns) || withoutRowID != spec.withoutRowID || strict != 1 {
		return fmt.Errorf("table flags differ (columns=%d without-rowid=%d strict=%d)", columnCount, withoutRowID, strict)
	}
	var createSQL string
	if err := conn.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&createSQL); err != nil {
		return err
	}
	compact := compactSchemaSQL(createSQL)
	for _, required := range spec.requiredSQL {
		if !strings.Contains(compact, required) {
			return fmt.Errorf("missing constraint %s", required)
		}
	}
	return nil
}

func compactSchemaSQL(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(value)), "")
}

// indexColumns lists the columns of index in key order.
func indexColumns(ctx context.Context, conn *sql.Conn, index string) ([]string, error) {
	var columns []string
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA index_info(%q)", index), nil, func(rows *sql.Rows) error {
		var sequence, cid int
		var name string
		if err := rows.Scan(&sequence, &cid, &name); err != nil {
			return err
		}
		columns = append(columns, name)
		return nil
	})
	return columns, err
}

func requireIndexColumns(ctx context.Context, conn *sql.Conn, index string, expected []string) error {
	columns, err := indexColumns(ctx, conn, index)
	if err != nil {
		return err
	}
	if !slices.Equal(columns, expected) {
		return fmt.Errorf("session database index %s has columns %v, want %v", index, columns, expected)
	}
	return nil
}

func requireUniqueColumn(ctx context.Context, conn *sql.Conn, table, column string) error {
	var uniqueIndexes []string
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA index_list(%q)", table), nil, func(rows *sql.Rows) error {
		var sequence, unique, partial int
		var name, origin string
		if err := rows.Scan(&sequence, &name, &unique, &origin, &partial); err != nil {
			return err
		}
		if unique == 1 && partial == 0 {
			uniqueIndexes = append(uniqueIndexes, name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, index := range uniqueIndexes {
		columns, err := indexColumns(ctx, conn, index)
		if err != nil {
			return err
		}
		if slices.Equal(columns, []string{column}) {
			return nil
		}
	}
	return fmt.Errorf("session database table %s lacks UNIQUE(%s)", table, column)
}

func validateForeignKeys(ctx context.Context, conn *sql.Conn, table string, expected map[string]bool) error {
	actual := make(map[string]bool)
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA foreign_key_list(%q)", table), nil, func(rows *sql.Rows) error {
		var id, sequence int
		var parent, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &sequence, &parent, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			return err
		}
		actual[from+">"+parent+"."+to+":"+strings.ToUpper(onDelete)] = true
		return nil
	})
	if err != nil {
		return err
	}
	if !maps.Equal(actual, expected) {
		return fmt.Errorf("session database table %s foreign keys differ: got %v", table, actual)
	}
	return nil
}

func applySchemaV7(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE TABLE IF NOT EXISTS model_metadata_cache(cache_key TEXT PRIMARY KEY NOT NULL, payload BLOB NOT NULL) STRICT`)
}
