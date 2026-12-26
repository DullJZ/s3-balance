package database

import (
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestSQLiteConnectionPragmas(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dsn         func(string) string
		wantTimeout int
	}{
		{"plain file", func(path string) string { return path }, 5000},
		{"URI with explicit timeout", func(path string) string { return "file:" + path + "?mode=rwc&_pragma=busy_timeout(7300)" }, 7300},
		{"path with existing query", func(path string) string { return path + "?_pragma=busy_timeout%3D2500" }, 2500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested directory", "balance.db")
			db, err := connectSQLite(tc.dsn(path), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pool.Close() })
			var journal string
			if err := db.Raw("PRAGMA journal_mode").Scan(&journal).Error; err != nil || !strings.EqualFold(journal, "wal") {
				t.Fatalf("journal_mode = %q, err = %v; want WAL", journal, err)
			}
			var timeout int
			if err := db.Raw("PRAGMA busy_timeout").Scan(&timeout).Error; err != nil || timeout != tc.wantTimeout {
				t.Fatalf("busy_timeout = %d, err = %v; want %d", timeout, err, tc.wantTimeout)
			}
		})
	}
}
