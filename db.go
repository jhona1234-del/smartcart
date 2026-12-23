package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	AppVersion           = "1.3.4"
	DefaultHouseholdID   = "casa-principal"
	DefaultHouseholdName = "Casa Principal"
	TermsVersion         = "2026-12-17"
)

var BRTLocation = time.FixedZone("BRT", -3*3600)

func nowBRT() time.Time {
	return time.Now().In(BRTLocation)
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func newInviteCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 5)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			out[i] = alphabet[i%len(alphabet)]
			continue
		}
		out[i] = alphabet[n.Int64()]
	}
	return "CASA-" + string(out)
}

func openDB(dbPath string) (*sql.DB, error) {
	dir := filepath.Dir(dbPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %s: %w", p, err)
		}
	}

	if err := createSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := migrateSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := ensureDefaultHousehold(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func createSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			username TEXT UNIQUE NOT NULL,
			display_name TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			terms_version TEXT NOT NULL,
			terms_accepted_at TEXT NOT NULL,
			created_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token_hash TEXT PRIMARY KEY,
			user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			active_household_id TEXT NOT NULL DEFAULT '',
			expires_at TEXT NOT NULL,
			created_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS households (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			invite_code TEXT UNIQUE NOT NULL,
			gemini_api_key TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL,
			created_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS household_members (
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at TEXT NOT NULL,
			approved_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (household_id, user_id)
		);`,
		`CREATE TABLE IF NOT EXISTS stores (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			cnpj TEXT NOT NULL DEFAULT '',
			legal_name TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(household_id, name)
		);`,
		`CREATE TABLE IF NOT EXISTS catalog_items (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			category TEXT NOT NULL DEFAULT 'Geral',
			default_unit TEXT NOT NULL DEFAULT 'un',
			default_pack_size REAL NOT NULL DEFAULT 1,
			default_note TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(household_id, name)
		);`,
		`CREATE TABLE IF NOT EXISTS shopping_list_items (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			item_id TEXT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
			planned_qty REAL NOT NULL DEFAULT 1,
			unit TEXT NOT NULL DEFAULT 'un',
			pack_size REAL NOT NULL DEFAULT 1,
			note TEXT NOT NULL DEFAULT '',
			checked INTEGER NOT NULL DEFAULT 0,
			paid_unit_price REAL NOT NULL DEFAULT 0,
			paid_total_price REAL NOT NULL DEFAULT 0,
			store_id TEXT NOT NULL DEFAULT '',
			checked_at TEXT NOT NULL DEFAULT '',
			added_by TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS purchase_trips (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			store_id TEXT NOT NULL,
			store_name TEXT NOT NULL,
			purchased_at TEXT NOT NULL,
			weekday INTEGER NOT NULL,
			total_spent REAL NOT NULL,
			items_count INTEGER NOT NULL,
			buyer_name TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS purchase_history (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			trip_id TEXT NOT NULL REFERENCES purchase_trips(id) ON DELETE CASCADE,
			item_id TEXT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
			store_id TEXT NOT NULL,
			store_name TEXT NOT NULL,
			purchased_at TEXT NOT NULL,
			weekday INTEGER NOT NULL,
			month INTEGER NOT NULL,
			qty REAL NOT NULL,
			unit TEXT NOT NULL,
			pack_size REAL NOT NULL,
			unit_price REAL NOT NULL,
			total_price REAL NOT NULL,
			normalized_price REAL NOT NULL,
			normalized_base TEXT NOT NULL,
			note TEXT NOT NULL DEFAULT '',
			buyer_name TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS nfce_aliases (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			raw_desc_norm TEXT NOT NULL,
			raw_code TEXT NOT NULL DEFAULT '',
			item_id TEXT NOT NULL REFERENCES catalog_items(id) ON DELETE CASCADE,
			default_note TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(household_id, raw_desc_norm)
		);`,
		`CREATE TABLE IF NOT EXISTS nfce_imports (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL REFERENCES households(id) ON DELETE CASCADE,
			access_key TEXT NOT NULL,
			store_name TEXT NOT NULL DEFAULT '',
			store_cnpj TEXT NOT NULL DEFAULT '',
			issued_at TEXT NOT NULL DEFAULT '',
			total_brl REAL NOT NULL DEFAULT 0,
			trip_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			UNIQUE(household_id, access_key)
		);`,
		`CREATE TABLE IF NOT EXISTS audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			household_id TEXT NOT NULL,
			user_name TEXT NOT NULL,
			action TEXT NOT NULL,
			details TEXT NOT NULL,
			created_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS feedback_reports (
			id TEXT PRIMARY KEY,
			household_id TEXT NOT NULL DEFAULT '',
			user_display TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT 'bug',
			message TEXT NOT NULL,
			contact TEXT NOT NULL DEFAULT '',
			app_version TEXT NOT NULL DEFAULT '',
			platform TEXT NOT NULL DEFAULT '',
			images_json TEXT NOT NULL DEFAULT '[]',
			diagnostics_json TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_list_household ON shopping_list_items(household_id, checked);`,
		`CREATE INDEX IF NOT EXISTS idx_hist_household_item ON purchase_history(household_id, item_id, purchased_at);`,
		`CREATE INDEX IF NOT EXISTS idx_hist_household_date ON purchase_history(household_id, purchased_at);`,
		`CREATE INDEX IF NOT EXISTS idx_audit_household ON audit_logs(household_id, id DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_nfce_aliases_house ON nfce_aliases(household_id, raw_desc_norm);`,
		`CREATE INDEX IF NOT EXISTS idx_nfce_imports_house ON nfce_imports(household_id, access_key);`,
		`CREATE INDEX IF NOT EXISTS idx_feedback_created ON feedback_reports(created_at DESC);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
	}
	return nil
}

func ensureColumn(db *sql.DB, table, col, ddlType string) error {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			if strings.EqualFold(name, col) {
				return nil
			}
		}
	}
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, ddlType)); err != nil {
		return fmt.Errorf("alter %s add %s: %w", table, col, err)
	}
	return nil
}

func migrateSchema(db *sql.DB) error {
	cols := [][3]string{
		{"catalog_items", "default_note", "TEXT NOT NULL DEFAULT ''"},
		{"purchase_history", "note", "TEXT NOT NULL DEFAULT ''"},
		{"stores", "cnpj", "TEXT NOT NULL DEFAULT ''"},
		{"stores", "legal_name", "TEXT NOT NULL DEFAULT ''"},
		{"households", "gemini_api_key", "TEXT NOT NULL DEFAULT ''"},
		{"feedback_reports", "images_json", "TEXT NOT NULL DEFAULT '[]'"},
		{"feedback_reports", "diagnostics_json", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		if err := ensureColumn(db, c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	return nil
}

func ensureDefaultHousehold(db *sql.DB) error {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM households WHERE id = ?`, DefaultHouseholdID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	now := nowBRT().Format(time.RFC3339)
	sysUserID := "user_ha_owner"
	if _, err := db.Exec(
		`INSERT OR IGNORE INTO users (id, username, display_name, password_hash, terms_version, terms_accepted_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		sysUserID, "ha_casa", "Casa (Home Assistant)", "!ingress-only!", TermsVersion, now, now,
	); err != nil {
		return err
	}

	code := newInviteCode()
	if _, err := db.Exec(
		`INSERT INTO households (id, name, invite_code, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
		DefaultHouseholdID, DefaultHouseholdName, code, sysUserID, now,
	); err != nil {
		return err
	}

	if _, err := db.Exec(
		`INSERT INTO household_members (household_id, user_id, role, status, created_at, approved_at)
		 VALUES (?, ?, 'owner', 'approved', ?, ?)`,
		DefaultHouseholdID, sysUserID, now, now,
	); err != nil {
		return err
	}

	seedStores := []string{"Zaffari", "Atacadão", "Carrefour", "Asun", "Mercado Local"}
	for _, s := range seedStores {
		_, _ = db.Exec(
			`INSERT OR IGNORE INTO stores (id, household_id, name, created_at) VALUES (?, ?, ?, ?)`,
			newID("st"), DefaultHouseholdID, s, now,
		)
	}

	writeAuditLog(db, DefaultHouseholdID, "Sistema", "HOUSEHOLD_INIT", fmt.Sprintf("Casa Principal criada (%s)", code))
	return nil
}

func writeAuditLog(db *sql.DB, householdID, userName, action, details string) {
	if strings.TrimSpace(householdID) == "" {
		householdID = "global"
	}
	_, _ = db.Exec(
		`INSERT INTO audit_logs (household_id, user_name, action, details, created_at) VALUES (?, ?, ?, ?, ?)`,
		householdID, userName, action, details, nowBRT().Format(time.RFC3339),
	)
}
