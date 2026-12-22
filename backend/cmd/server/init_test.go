package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInitEmpty(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "fresh")
	if err := initEmpty(dir); err != nil {
		t.Fatal(err)
	}
	if err := runPreflightCheck(dir, ""); err != nil {
		t.Fatal(err)
	}
	if initEmpty(dir) == nil {
		t.Fatal("existing database accepted")
	}
	for _, name := range []string{"market.duckdb", "oltp.db", "oltp.db-wal", "unrelated"} {
		partial := t.TempDir()
		if err := os.WriteFile(filepath.Join(partial, name), []byte("sentinel"), 0600); err != nil {
			t.Fatal(err)
		}
		if initEmpty(partial) == nil {
			t.Fatal(name)
		}
		entries, _ := os.ReadDir(partial)
		if len(entries) != 1 {
			t.Fatal(entries)
		}
	}
}
