package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"

	"formawatch/internal/domain"
)

// PreviewRules reads the existing rules without bootstrapping or migrating.
func PreviewRules(ctx context.Context, path string) ([]domain.Rule, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, false, errors.New("database must be a regular file with no group or other permissions")
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, false, err
	}
	if version == 0 {
		return nil, false, nil
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, false, err
	}
	if version < 0 || version > len(entries) {
		return nil, false, fmt.Errorf("unsupported schema version %d", version)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM rules").Scan(&count); err != nil {
		return nil, false, err
	}
	if count == 0 && version >= 2 {
		var initialized bool
		err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM service_state WHERE key='rules_bootstrapped')").Scan(&initialized)
		if err != nil || !initialized {
			return nil, false, err
		}
	} else if count == 0 {
		return nil, false, nil
	}

	query := "SELECT config,active FROM rules"
	if version >= 2 {
		query += " WHERE removed=0"
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY id")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var rules []domain.Rule
	for rows.Next() {
		var r domain.Rule
		var raw []byte
		var active bool
		if err := rows.Scan(&raw, &active); err != nil {
			return nil, false, err
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, false, fmt.Errorf("read preview rule: %w", err)
		}
		r.Enabled = active
		rules = append(rules, r)
	}
	return rules, true, rows.Err()
}
