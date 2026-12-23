package bridge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type sharedKeySlot struct {
	Key             string
	CurrentMemoryID string
	Version         int
	Kind            string
	Content         string
	Body            string
	Importance      float64
	Veracity        string
	MetadataJSON    string
	OwnedMemoryID   bool
	WrittenBy       string
	UpdatedBy       string
	CreatedAt       string
	UpdatedAt       string
}

type sharedKeyHistoryEntry struct {
	Key                  string
	Version              int
	MemoryID             string
	Kind                 string
	Content              string
	Body                 string
	Importance           float64
	Veracity             string
	MetadataJSON         string
	WrittenBy            string
	CreatedAt            string
	SupersededAt         *string
	SupersededByVersion  *int
	SupersededByMemoryID *string
}

// sharedStore manages read-only direct lookups against upstream's shared surface SQLite DB
// and persistent logical key/version/history tracking in bridge_shared_keys.db.
type sharedStore struct {
	mu           sync.Mutex // serializes keyed shared write/supersede mutations
	pathMu       sync.RWMutex
	sharedDBPath string
	keysDBPath   string
	keysDB       *sql.DB
}

func newSharedStore(sharedDBPath, keysDBPath string) (*sharedStore, error) {
	s := &sharedStore{
		sharedDBPath: strings.TrimSpace(sharedDBPath),
		keysDBPath:   strings.TrimSpace(keysDBPath),
	}
	if s.keysDBPath == "" && s.sharedDBPath != "" {
		s.keysDBPath = filepath.Join(filepath.Dir(s.sharedDBPath), "bridge_shared_keys.db")
	}
	if err := s.openKeysDB(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *sharedStore) openKeysDB() error {
	dsn := ":memory:"
	if s.keysDBPath != "" {
		if err := os.MkdirAll(filepath.Dir(s.keysDBPath), 0o775); err != nil {
			return fmt.Errorf("create shared keys db dir: %w", err)
		}
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(s.keysDBPath)}
		q := u.Query()
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open shared keys db: %w", err)
	}
	if s.keysDBPath == "" {
		// Keep single connection for :memory: so DDL persists for the store lifetime.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
	}
	ddl := `
CREATE TABLE IF NOT EXISTS shared_key_slots (
	key TEXT PRIMARY KEY,
	current_memory_id TEXT NOT NULL,
	version INTEGER NOT NULL,
	kind TEXT NOT NULL,
	content TEXT NOT NULL,
	body TEXT NOT NULL,
	importance REAL NOT NULL,
	veracity TEXT NOT NULL,
	metadata_json TEXT NOT NULL,
	owned_memory_id INTEGER NOT NULL DEFAULT 1,
	written_by TEXT NOT NULL DEFAULT '',
	updated_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_shared_key_slots_memid ON shared_key_slots(current_memory_id);

CREATE TABLE IF NOT EXISTS shared_key_history (
	key TEXT NOT NULL,
	version INTEGER NOT NULL,
	memory_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	content TEXT NOT NULL,
	body TEXT NOT NULL,
	importance REAL NOT NULL,
	veracity TEXT NOT NULL,
	metadata_json TEXT NOT NULL,
	written_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	superseded_at TEXT,
	superseded_by_version INTEGER,
	superseded_by_memory_id TEXT,
	PRIMARY KEY (key, version)
);
CREATE INDEX IF NOT EXISTS idx_shared_key_history_memid ON shared_key_history(memory_id);
`
	if _, err := db.Exec(ddl); err != nil {
		_ = db.Close()
		return fmt.Errorf("init shared keys schema: %w", err)
	}
	s.keysDB = db
	return nil
}

func (s *sharedStore) Close() error {
	s.pathMu.Lock()
	defer s.pathMu.Unlock()
	if s.keysDB != nil {
		err := s.keysDB.Close()
		s.keysDB = nil
		return err
	}
	return nil
}

func (s *sharedStore) getSharedDBPath() string {
	s.pathMu.RLock()
	defer s.pathMu.RUnlock()
	return s.sharedDBPath
}

// setSharedDBPathIfEmpty records the upstream shared_db path discovered at runtime
// and migrates from an in-memory keys DB to a persistent on-disk keys DB if the
// shared DB directory exists on disk.
func (s *sharedStore) setSharedDBPathIfEmpty(discovered string) {
	discovered = strings.TrimSpace(discovered)
	if discovered == "" {
		return
	}
	s.pathMu.Lock()
	defer s.pathMu.Unlock()
	if s.sharedDBPath != "" {
		return
	}
	if _, err := os.Stat(discovered); err != nil {
		// In unit test mocks that return synthetic paths like "/tmp/shared.db"
		// without creating a SQLite file, keep the in-memory keys DB isolated.
		return
	}
	s.sharedDBPath = discovered
	if s.keysDBPath == "" {
		candidateKeys := filepath.Join(filepath.Dir(discovered), "bridge_shared_keys.db")
		oldDB := s.keysDB
		s.keysDBPath = candidateKeys
		if err := s.openKeysDB(); err != nil {
			s.keysDBPath = ""
			s.keysDB = oldDB
			return
		}
		if oldDB != nil {
			_ = oldDB.Close()
		}
	}
}

func computeUpstreamSurfaceID(content string) string {
	normalized := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(content))), " ")
	sum := sha256.Sum256([]byte("surface:v1:" + normalized))
	return "sf_" + hex.EncodeToString(sum[:])[:24]
}

func splitSurfacePrefix(surfaceContent string) (kind string, body string) {
	trimmed := strings.TrimSpace(surfaceContent)
	lower := strings.ToLower(trimmed)
	prefixes := []struct {
		prefix string
		kind   string
	}{
		{"surface meta:", "meta"},
		{"surface preference:", "preference"},
		{"surface correction:", "correction"},
		{"surface identity:", "identity"},
		{"surface fact:", "fact"},
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p.prefix) {
			return p.kind, strings.TrimSpace(trimmed[len(p.prefix):])
		}
	}
	return "meta", trimmed
}

// splitSurfacePrefixExact splits surfaceContent into (kind, prefix, body) such that
// prefix + body == surfaceContent holds identically for all inputs.
func splitSurfacePrefixExact(surfaceContent string) (kind string, prefix string, body string) {
	trimmedLeft := strings.TrimLeftFunc(surfaceContent, unicode.IsSpace)
	leadingLen := len(surfaceContent) - len(trimmedLeft)
	lower := strings.ToLower(trimmedLeft)
	prefixes := []struct {
		prefix string
		kind   string
	}{
		{"surface meta:", "meta"},
		{"surface preference:", "preference"},
		{"surface correction:", "correction"},
		{"surface identity:", "identity"},
		{"surface fact:", "fact"},
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p.prefix) {
			afterPrefix := trimmedLeft[len(p.prefix):]
			trimmedBody := strings.TrimLeftFunc(afterPrefix, unicode.IsSpace)
			prefixLen := leadingLen + len(p.prefix) + (len(afterPrefix) - len(trimmedBody))
			return p.kind, surfaceContent[:prefixLen], surfaceContent[prefixLen:]
		}
	}
	return "meta", surfaceContent[:leadingLen], surfaceContent[leadingLen:]
}

func openReadOnlySQLite(dbPath string) (*sql.DB, error) {
	if dbPath == "" {
		return nil, os.ErrNotExist
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(1)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}

type rawSurfaceRow struct {
	ID                 string
	Content            string
	Source             string
	Timestamp          string
	SessionID          string
	Importance         float64
	MetadataJSON       string
	Veracity           string
	CreatedAt          string
	AuthorID           *string
	AuthorType         *string
	Scope              string
	ValidUntil         *string
	SupersededBy       *string
	EventDate          *string
	EventDatePrecision *string
	MemoryStore        string
	Active             bool
}

func (s *sharedStore) querySurfaceRowByID(ctx context.Context, memoryID string) (*rawSurfaceRow, bool, error) {
	dbPath := s.getSharedDBPath()
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer db.Close()

	row := &rawSurfaceRow{}
	var activeInt int
	err = db.QueryRowContext(ctx, `
		SELECT id, content, COALESCE(source, ''), COALESCE(timestamp, ''), COALESCE(session_id, ''),
		       COALESCE(importance, 0.8), COALESCE(metadata_json, '{}'), COALESCE(veracity, 'unknown'),
		       COALESCE(CAST(created_at AS TEXT), ''), author_id, author_type, COALESCE(scope, 'global'),
		       valid_until, superseded_by,
		       CASE WHEN superseded_by IS NULL AND (valid_until IS NULL OR julianday(valid_until) > julianday('now')) THEN 1 ELSE 0 END AS is_active
		FROM working_memory
		WHERE id = ? AND (session_id = 'mcp_shared_surface' OR scope = 'global')
		LIMIT 1
	`, memoryID).Scan(
		&row.ID, &row.Content, &row.Source, &row.Timestamp, &row.SessionID,
		&row.Importance, &row.MetadataJSON, &row.Veracity,
		&row.CreatedAt, &row.AuthorID, &row.AuthorType, &row.Scope,
		&row.ValidUntil, &row.SupersededBy, &activeInt,
	)
	if err == nil {
		row.MemoryStore = "working"
		row.Active = activeInt == 1
		return row, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, true, err
	}

	// Fallback to episodic_memory if table exists.
	var hasEpisodic int
	if tblErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='episodic_memory'`).Scan(&hasEpisodic); tblErr == nil && hasEpisodic > 0 {
		err = db.QueryRowContext(ctx, `
			SELECT id, content, COALESCE(source, ''), COALESCE(timestamp, ''), COALESCE(session_id, ''),
			       COALESCE(importance, 0.8), COALESCE(metadata_json, '{}'), COALESCE(veracity, 'unknown'),
			       COALESCE(CAST(created_at AS TEXT), ''), author_id, author_type, COALESCE(scope, 'global'),
			       valid_until, superseded_by, event_date, event_date_precision,
			       CASE WHEN superseded_by IS NULL AND (valid_until IS NULL OR julianday(valid_until) > julianday('now')) THEN 1 ELSE 0 END AS is_active
			FROM episodic_memory
			WHERE id = ? AND (session_id = 'mcp_shared_surface' OR scope = 'global')
			LIMIT 1
		`, memoryID).Scan(
			&row.ID, &row.Content, &row.Source, &row.Timestamp, &row.SessionID,
			&row.Importance, &row.MetadataJSON, &row.Veracity,
			&row.CreatedAt, &row.AuthorID, &row.AuthorType, &row.Scope,
			&row.ValidUntil, &row.SupersededBy, &row.EventDate, &row.EventDatePrecision, &activeInt,
		)
		if err == nil {
			row.MemoryStore = "episodic"
			row.Active = activeInt == 1
			return row, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, true, err
		}
	}
	return nil, true, nil
}

func (s *sharedStore) hasActiveSurfaceContent(ctx context.Context, surfaceContent string) (bool, bool) {
	dbPath := s.getSharedDBPath()
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return false, false
	}
	defer db.Close()
	var exists int
	qErr := db.QueryRowContext(ctx, `
		SELECT 1 FROM working_memory
		WHERE session_id = 'mcp_shared_surface' AND content = ?
		  AND superseded_by IS NULL
		  AND (valid_until IS NULL OR julianday(valid_until) > julianday('now'))
		LIMIT 1
	`, surfaceContent).Scan(&exists)
	return qErr == nil && exists == 1, true
}

func (s *sharedStore) hasActiveMemoryID(ctx context.Context, memoryID string) (exists bool, dbAvailable bool, err error) {
	row, hasDB, err := s.querySurfaceRowByID(ctx, memoryID)
	if err != nil {
		return false, false, err
	}
	if !hasDB {
		return false, false, nil
	}
	return row != nil && row.Active, true, nil
}

func formatSurfaceMemoryMap(row *rawSurfaceRow, slot *sharedKeySlot) map[string]any {
	derivedKind, prefix, body := splitSurfacePrefixExact(row.Content)
	var metaParsed map[string]any
	if row.MetadataJSON != "" {
		dec := json.NewDecoder(strings.NewReader(row.MetadataJSON))
		dec.UseNumber()
		_ = dec.Decode(&metaParsed)
	}
	if metaParsed != nil {
		if k, ok := metaParsed["surface_kind"].(string); ok && strings.TrimSpace(k) != "" {
			derivedKind = strings.TrimSpace(k)
		}
	}
	veracity := row.Veracity
	if (veracity == "" || veracity == "unknown") && metaParsed != nil {
		if sv, ok := metaParsed["surface_veracity"].(string); ok && sv != "" {
			veracity = sv
		}
	}
	var authorID any
	if row.AuthorID != nil {
		authorID = *row.AuthorID
	}
	var authorType any
	if row.AuthorType != nil {
		authorType = *row.AuthorType
	}
	var validUntil any
	if row.ValidUntil != nil {
		validUntil = *row.ValidUntil
	}
	var supersededBy any
	if row.SupersededBy != nil {
		supersededBy = *row.SupersededBy
	}
	mem := map[string]any{
		"id":             row.ID,
		"content":        row.Content,
		"prefix":         prefix,
		"body":           body,
		"kind":           derivedKind,
		"source":         row.Source,
		"timestamp":      row.Timestamp,
		"session_id":     row.SessionID,
		"importance":     row.Importance,
		"metadata":       row.MetadataJSON,
		"veracity":       veracity,
		"created_at":     row.CreatedAt,
		"author_id":      authorID,
		"author_type":    authorType,
		"scope":          row.Scope,
		"valid_until":    validUntil,
		"superseded_by":  supersededBy,
		"active":         row.Active,
		"shared_surface": true,
		"store":          "surface",
		"memory_store":   row.MemoryStore,
		"content_length": utf8.RuneCountInString(row.Content),
		"truncated":      false,
	}
	if metaParsed != nil {
		mem["metadata_parsed"] = metaParsed
		if k, ok := metaParsed["shared_key"].(string); ok && k != "" {
			mem["key"] = k
		}
		if v, ok := metaParsed["shared_version"]; ok && v != nil {
			mem["version"] = v
		}
	}
	if row.EventDate != nil {
		mem["event_date"] = *row.EventDate
	}
	if row.EventDatePrecision != nil {
		mem["event_date_precision"] = *row.EventDatePrecision
	}
	if slot != nil {
		mem["key"] = slot.Key
		mem["version"] = slot.Version
		if slot.WrittenBy != "" {
			mem["written_by"] = slot.WrittenBy
		}
		if slot.UpdatedBy != "" {
			mem["updated_by"] = slot.UpdatedBy
		}
	}
	return mem
}

func formatSlotFallbackMemoryMap(slot *sharedKeySlot) map[string]any {
	prefix := ""
	body := slot.Body
	if slot.Content != "" {
		_, prefix, body = splitSurfacePrefixExact(slot.Content)
	}
	var metaParsed map[string]any
	if slot.MetadataJSON != "" {
		dec := json.NewDecoder(strings.NewReader(slot.MetadataJSON))
		dec.UseNumber()
		_ = dec.Decode(&metaParsed)
	}
	mem := map[string]any{
		"id":             slot.CurrentMemoryID,
		"key":            slot.Key,
		"version":        slot.Version,
		"content":        slot.Content,
		"prefix":         prefix,
		"body":           body,
		"kind":           slot.Kind,
		"source":         "surface_manual",
		"timestamp":      slot.UpdatedAt,
		"session_id":     "mcp_shared_surface",
		"importance":     slot.Importance,
		"metadata":       slot.MetadataJSON,
		"veracity":       slot.Veracity,
		"created_at":     slot.CreatedAt,
		"author_id":      nil,
		"author_type":    nil,
		"scope":          "global",
		"valid_until":    nil,
		"superseded_by":  nil,
		"active":         true,
		"shared_surface": true,
		"store":          "surface",
		"memory_store":   "working",
		"content_length": utf8.RuneCountInString(slot.Content),
		"truncated":      false,
	}
	if metaParsed != nil {
		mem["metadata_parsed"] = metaParsed
	}
	if slot.WrittenBy != "" {
		mem["written_by"] = slot.WrittenBy
	}
	if slot.UpdatedBy != "" {
		mem["updated_by"] = slot.UpdatedBy
	}
	return mem
}

func (s *sharedStore) getSlotByKey(ctx context.Context, key string) (*sharedKeySlot, error) {
	if s.keysDB == nil {
		return nil, nil
	}
	slot := &sharedKeySlot{}
	var ownedInt int
	err := s.keysDB.QueryRowContext(ctx, `
		SELECT key, current_memory_id, version, kind, content, body,
		       importance, veracity, metadata_json, owned_memory_id,
		       written_by, updated_by, created_at, updated_at
		FROM shared_key_slots
		WHERE key = ?
	`, key).Scan(
		&slot.Key, &slot.CurrentMemoryID, &slot.Version, &slot.Kind, &slot.Content, &slot.Body,
		&slot.Importance, &slot.Veracity, &slot.MetadataJSON, &ownedInt,
		&slot.WrittenBy, &slot.UpdatedBy, &slot.CreatedAt, &slot.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slot.OwnedMemoryID = ownedInt != 0
	return slot, nil
}

func (s *sharedStore) getSlotByMemoryID(ctx context.Context, memoryID string) (*sharedKeySlot, error) {
	if s.keysDB == nil {
		return nil, nil
	}
	slot := &sharedKeySlot{}
	var ownedInt int
	err := s.keysDB.QueryRowContext(ctx, `
		SELECT key, current_memory_id, version, kind, content, body,
		       importance, veracity, metadata_json, owned_memory_id,
		       written_by, updated_by, created_at, updated_at
		FROM shared_key_slots
		WHERE current_memory_id = ?
		ORDER BY updated_at DESC
		LIMIT 1
	`, memoryID).Scan(
		&slot.Key, &slot.CurrentMemoryID, &slot.Version, &slot.Kind, &slot.Content, &slot.Body,
		&slot.Importance, &slot.Veracity, &slot.MetadataJSON, &ownedInt,
		&slot.WrittenBy, &slot.UpdatedBy, &slot.CreatedAt, &slot.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slot.OwnedMemoryID = ownedInt != 0
	return slot, nil
}

func (s *sharedStore) maxHistoryVersion(ctx context.Context, key string) (int, error) {
	if s.keysDB == nil {
		return 0, nil
	}
	var maxVer sql.NullInt64
	if err := s.keysDB.QueryRowContext(ctx, `SELECT MAX(version) FROM shared_key_history WHERE key = ?`, key).Scan(&maxVer); err != nil {
		return 0, err
	}
	if maxVer.Valid {
		return int(maxVer.Int64), nil
	}
	return 0, nil
}

func (s *sharedStore) otherKeyUsesMemoryID(ctx context.Context, excludeKey, memoryID string) (bool, error) {
	if memoryID == "" {
		return false, nil
	}
	if s == nil || s.keysDB == nil {
		return false, errors.New("shared keys db unavailable")
	}
	var cnt int
	err := s.keysDB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM shared_key_slots
		WHERE current_memory_id = ? AND key != ?
	`, memoryID, excludeKey).Scan(&cnt)
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func (s *sharedStore) recordKeyUpsert(ctx context.Context, prev *sharedKeySlot, next sharedKeySlot) error {
	if s.keysDB == nil {
		return nil
	}
	tx, err := s.keysDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	ownedInt := 0
	if next.OwnedMemoryID {
		ownedInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO shared_key_slots (
			key, current_memory_id, version, kind, content, body,
			importance, veracity, metadata_json, owned_memory_id,
			written_by, updated_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			current_memory_id = excluded.current_memory_id,
			version = excluded.version,
			kind = excluded.kind,
			content = excluded.content,
			body = excluded.body,
			importance = excluded.importance,
			veracity = excluded.veracity,
			metadata_json = excluded.metadata_json,
			owned_memory_id = excluded.owned_memory_id,
			written_by = excluded.written_by,
			updated_by = excluded.updated_by,
			updated_at = excluded.updated_at
	`, next.Key, next.CurrentMemoryID, next.Version, next.Kind, next.Content, next.Body,
		next.Importance, next.Veracity, next.MetadataJSON, ownedInt,
		next.WrittenBy, next.UpdatedBy, next.CreatedAt, next.UpdatedAt)
	if err != nil {
		return err
	}

	if prev != nil {
		_, err = tx.ExecContext(ctx, `
			UPDATE shared_key_history
			SET superseded_at = ?, superseded_by_version = ?, superseded_by_memory_id = ?
			WHERE key = ? AND version = ? AND superseded_at IS NULL
		`, next.UpdatedAt, next.Version, next.CurrentMemoryID, prev.Key, prev.Version)
		if err != nil {
			return err
		}
	}

	writer := next.UpdatedBy
	if writer == "" {
		writer = next.WrittenBy
	}
	_, err = tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO shared_key_history (
			key, version, memory_id, kind, content, body,
			importance, veracity, metadata_json, written_by, created_at,
			superseded_at, superseded_by_version, superseded_by_memory_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL)
	`, next.Key, next.Version, next.CurrentMemoryID, next.Kind, next.Content, next.Body,
		next.Importance, next.Veracity, next.MetadataJSON, writer, next.UpdatedAt)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *sharedStore) indexedMemoryIDs(ctx context.Context, memoryIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if s == nil || s.keysDB == nil || len(memoryIDs) == 0 {
		return out, nil
	}
	seen := map[string]bool{}
	unique := make([]any, 0, len(memoryIDs))
	placeholders := make([]string, 0, len(memoryIDs))
	for _, raw := range memoryIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
		placeholders = append(placeholders, "?")
	}
	if len(unique) == 0 {
		return out, nil
	}
	rows, err := s.keysDB.QueryContext(ctx,
		`SELECT DISTINCT current_memory_id FROM shared_key_slots WHERE current_memory_id IN (`+strings.Join(placeholders, ",")+`)`,
		unique...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, scanErr
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// retireSlotsByMemoryID atomically marks active history rows for matching slots
// superseded and removes those slots without deleting history.
func (s *sharedStore) retireSlotsByMemoryID(ctx context.Context, memoryID string) (int, error) {
	memoryID = strings.TrimSpace(memoryID)
	if s == nil || s.keysDB == nil || memoryID == "" {
		return 0, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.keysDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE shared_key_history
		SET superseded_at = ?
		WHERE superseded_at IS NULL
		  AND (key, version) IN (
			SELECT key, version FROM shared_key_slots WHERE current_memory_id = ?
		  )
	`, now, memoryID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM shared_key_slots WHERE current_memory_id = ?`, memoryID)
	if err != nil {
		return 0, err
	}
	aff, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(aff), nil
}

func (s *sharedStore) retireByMemoryID(ctx context.Context, memoryID string) {
	_, _ = s.retireSlotsByMemoryID(ctx, memoryID)
}

func (s *sharedStore) loadKeyHistory(ctx context.Context, key string) ([]map[string]any, error) {
	return s.loadKeyHistoryWithOptions(ctx, key, false, true)
}

func (s *sharedStore) loadKeyHistoryWithOptions(ctx context.Context, key string, redactForgotten bool, includeContent bool) ([]map[string]any, error) {
	if s.keysDB == nil {
		return nil, nil
	}
	rows, err := s.keysDB.QueryContext(ctx, `
		SELECT version, memory_id, kind, content, body, importance, veracity,
		       metadata_json, written_by, created_at, superseded_at,
		       superseded_by_version, superseded_by_memory_id
		FROM shared_key_history
		WHERE key = ?
		ORDER BY version DESC
	`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []map[string]any
	for rows.Next() {
		var h sharedKeyHistoryEntry
		var supAt, supMem sql.NullString
		var supVer sql.NullInt64
		if err := rows.Scan(
			&h.Version, &h.MemoryID, &h.Kind, &h.Content, &h.Body, &h.Importance, &h.Veracity,
			&h.MetadataJSON, &h.WrittenBy, &h.CreatedAt, &supAt, &supVer, &supMem,
		); err != nil {
			return nil, err
		}
		entry := map[string]any{
			"key":        key,
			"version":    h.Version,
			"memory_id":  h.MemoryID,
			"kind":       h.Kind,
			"importance": h.Importance,
			"veracity":   h.Veracity,
			"written_by": h.WrittenBy,
			"created_at": h.CreatedAt,
			"active":     !supAt.Valid,
		}
		if redactForgotten && supAt.Valid && !supVer.Valid && !supMem.Valid {
			entry["forgotten"] = true
		} else {
			_, prefix, body := splitSurfacePrefixExact(h.Content)
			entry["prefix"] = prefix
			entry["body"] = body
			if includeContent {
				entry["content"] = h.Content
			}
			entry["metadata"] = h.MetadataJSON
		}
		if supAt.Valid {
			entry["superseded_at"] = supAt.String
		}
		if supVer.Valid {
			entry["superseded_by_version"] = int(supVer.Int64)
		}
		if supMem.Valid {
			entry["superseded_by_memory_id"] = supMem.String
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// getByID performs a pure read lookup strictly against the shared surface store.
func (s *sharedStore) getByID(ctx context.Context, memoryID string, includeHistory bool, includeContent bool) (map[string]any, error) {
	memoryID = strings.TrimSpace(memoryID)
	slot, _ := s.getSlotByMemoryID(ctx, memoryID)
	row, hasDB, err := s.querySurfaceRowByID(ctx, memoryID)
	if err != nil {
		return nil, err
	}

	sharedDB := s.getSharedDBPath()
	if row != nil && row.Active {
		mem := formatSurfaceMemoryMap(row, slot)
		if !includeContent {
			delete(mem, "content")
		}
		resp := map[string]any{
			"status":    "ok",
			"ok":        true,
			"found":     true,
			"store":     "surface",
			"memory_id": memoryID,
			"memory":    mem,
		}
		if sharedDB != "" {
			resp["shared_db"] = sharedDB
		}
		if slot != nil {
			resp["key"] = slot.Key
			resp["version"] = slot.Version
			if includeHistory {
				if hist, hErr := s.loadKeyHistoryWithOptions(ctx, slot.Key, false, includeContent); hErr == nil {
					resp["history"] = hist
				}
			}
		}
		return resp, nil
	}

	// Support mock unit tests where no disk shared SQLite DB exists, serving from slot state.
	if !hasDB && slot != nil {
		mem := formatSlotFallbackMemoryMap(slot)
		if !includeContent {
			delete(mem, "content")
		}
		resp := map[string]any{
			"status":    "ok",
			"ok":        true,
			"found":     true,
			"store":     "surface",
			"memory_id": memoryID,
			"key":       slot.Key,
			"version":   slot.Version,
			"memory":    mem,
		}
		if includeHistory {
			if hist, hErr := s.loadKeyHistoryWithOptions(ctx, slot.Key, false, includeContent); hErr == nil {
				resp["history"] = hist
			}
		}
		return resp, nil
	}

	// Check if this memory_id was a prior keyed revision that has been superseded.
	if s.keysDB != nil {
		var histKey, histKind, histContent, histBody, histCreated string
		var histVer int
		var supAt, supMem sql.NullString
		var supVer sql.NullInt64
		hErr := s.keysDB.QueryRowContext(ctx, `
			SELECT key, version, kind, content, body, created_at,
			       superseded_at, superseded_by_version, superseded_by_memory_id
			FROM shared_key_history
			WHERE memory_id = ?
			ORDER BY version DESC
			LIMIT 1
		`, memoryID).Scan(&histKey, &histVer, &histKind, &histContent, &histBody, &histCreated, &supAt, &supVer, &supMem)
		if hErr == nil && supAt.Valid {
			curSlot, _ := s.getSlotByKey(ctx, histKey)
			resp := map[string]any{
				"status":     "superseded",
				"ok":         true,
				"found":      false,
				"active":     false,
				"store":      "surface",
				"memory_id":  memoryID,
				"key":        histKey,
				"version":    histVer,
				"get_tool":   "mnemosyne_shared_get",
				"get_by_key": map[string]any{"key": histKey},
			}
			if supMem.Valid {
				resp["superseded_by"] = supMem.String
			}
			if supVer.Valid {
				resp["superseded_by_version"] = int(supVer.Int64)
			}
			if curSlot != nil {
				resp["current_memory_id"] = curSlot.CurrentMemoryID
				resp["current_version"] = curSlot.Version
			}
			if sharedDB != "" {
				resp["shared_db"] = sharedDB
			}
			if includeHistory {
				_, histPrefix, histParsedBody := splitSurfacePrefixExact(histContent)
				histMem := map[string]any{
					"id":         memoryID,
					"key":        histKey,
					"version":    histVer,
					"kind":       histKind,
					"prefix":     histPrefix,
					"body":       histParsedBody,
					"created_at": histCreated,
					"active":     false,
				}
				if includeContent {
					histMem["content"] = histContent
				}
				resp["historical_memory"] = histMem
			}
			return resp, nil
		}
	}

	if row != nil && !row.Active {
		// Row existed in working_memory/episodic_memory but was invalidated/expired.
		resp := map[string]any{
			"status":    "not_found",
			"ok":        true,
			"found":     false,
			"active":    false,
			"store":     "surface",
			"memory_id": memoryID,
		}
		if row.SupersededBy != nil {
			resp["superseded_by"] = *row.SupersededBy
		}
		if sharedDB != "" {
			resp["shared_db"] = sharedDB
		}
		return resp, nil
	}

	resp := map[string]any{
		"status":    "not_found",
		"ok":        true,
		"found":     false,
		"store":     "surface",
		"memory_id": memoryID,
	}
	if sharedDB != "" {
		resp["shared_db"] = sharedDB
	}
	return resp, nil
}

// getByKey looks up the single current revision for a logical shared key.
func (s *sharedStore) getByKey(ctx context.Context, key string, includeHistory bool, includeContent bool) (map[string]any, error) {
	key = strings.TrimSpace(key)
	slot, err := s.getSlotByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	sharedDB := s.getSharedDBPath()
	if slot != nil {
		row, hasDB, qErr := s.querySurfaceRowByID(ctx, slot.CurrentMemoryID)
		if qErr != nil {
			return nil, qErr
		}
		if hasDB && (row == nil || !row.Active) {
			// Underlying row was deleted/invalidated outside keyed workflow; retire slot.
			s.retireByMemoryID(ctx, slot.CurrentMemoryID)
			slot = nil
		} else {
			var mem map[string]any
			if row != nil {
				mem = formatSurfaceMemoryMap(row, slot)
			} else {
				mem = formatSlotFallbackMemoryMap(slot)
			}
			if !includeContent {
				delete(mem, "content")
			}
			resp := map[string]any{
				"status":    "ok",
				"ok":        true,
				"found":     true,
				"store":     "surface",
				"key":       slot.Key,
				"version":   slot.Version,
				"memory_id": slot.CurrentMemoryID,
				"memory":    mem,
			}
			if sharedDB != "" {
				resp["shared_db"] = sharedDB
			}
			if includeHistory {
				if hist, hErr := s.loadKeyHistoryWithOptions(ctx, key, false, includeContent); hErr == nil {
					resp["history"] = hist
				}
			}
			return resp, nil
		}
	}

	resp := map[string]any{
		"status": "not_found",
		"ok":     true,
		"found":  false,
		"store":  "surface",
		"key":    key,
	}
	if sharedDB != "" {
		resp["shared_db"] = sharedDB
	}
	if includeHistory {
		if hist, hErr := s.loadKeyHistoryWithOptions(ctx, key, false, includeContent); hErr == nil && len(hist) > 0 {
			resp["history"] = hist
		}
	}
	return resp, nil
}

// enrichSharedRecallResults annotates shared_recall hits with retrieval instructions and key/version metadata.
func (s *sharedStore) enrichSharedRecallResults(ctx context.Context, results []any) {
	for _, rawItem := range results {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		id, _ := item["id"].(string)
		item["store"] = "surface"
		item["get_tool"] = "mnemosyne_shared_get"
		if id != "" {
			item["get_arguments"] = map[string]any{"memory_id": id}
		}
		if s != nil && id != "" {
			if slot, err := s.getSlotByMemoryID(ctx, id); err == nil && slot != nil {
				item["key"] = slot.Key
				item["version"] = slot.Version
				item["get_by_key_arguments"] = map[string]any{"key": slot.Key}
			}
		}
	}
}
