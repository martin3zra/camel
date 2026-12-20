package camel

import (
	"database/sql"
	"testing"
	"testing/fstest"
)

func TestRunnerWithDBAndFS(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // every pooled connection would otherwise get its own empty :memory: database
	defer db.Close()

	fsys := fstest.MapFS{
		"0002_second.sql": {Data: []byte("CREATE TABLE b (id INTEGER PRIMARY KEY);")},
		"0001_first.sql":  {Data: []byte("CREATE TABLE a (id INTEGER PRIMARY KEY);")},
		"notes.txt":       {Data: []byte("ignored")},
	}
	cfg := DefaultConfig()

	r, err := NewRunnerWithDB(cfg, db, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Migrate(false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// A second run applies nothing and does not fail.
	if err := r.Migrate(false); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	status, err := r.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(status) != 2 || status[0].Name != "0001_first.sql" || !status[0].Applied || !status[1].Applied {
		t.Fatalf("unexpected status: %+v", status)
	}
	for _, table := range []string{"a", "b"} {
		var got string
		if err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name = ?", table).Scan(&got); err != nil {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}

	// The caller owns the handle: Close on the runner must leave it usable.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("runner closed the caller's database: %v", err)
	}
}

func TestRunnerWithDBRejectsNil(t *testing.T) {
	if _, err := NewRunnerWithDB(DefaultConfig(), nil, fstest.MapFS{}); err == nil {
		t.Fatal("expected error for nil db")
	}
	db, _ := sql.Open("sqlite", ":memory:")
	defer db.Close()
	if _, err := NewRunnerWithDB(DefaultConfig(), db, nil); err == nil {
		t.Fatal("expected error for nil fs")
	}
}
