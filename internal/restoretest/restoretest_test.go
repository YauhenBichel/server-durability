// Copyright 2026 Yauhen Bichel
// SPDX-License-Identifier: Apache-2.0

package restoretest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/YauhenBichel/server-durability/internal/audit"
	"github.com/YauhenBichel/server-durability/internal/backup"
	"github.com/YauhenBichel/server-durability/internal/config"
)

// fakeTool is a backup.Tool without restic: its snapshot maps a path, the way the backup job gave it, to a
// file or directory on disk holding what the snapshot has for it. Restore copies that to target+path, the
// layout restic restore gives.
type fakeTool struct {
	snapshot   map[string]string
	pathsErr   error
	restoreErr map[string]error
	hang       bool // Restore waits until the context ends, like a restic that never answers
	restored   []string
}

var _ backup.Tool = (*fakeTool)(nil)

func (f *fakeTool) Latest(context.Context) (backup.Snapshot, error) {
	return backup.Snapshot{ID: "fake", Time: time.Now()}, nil
}

func (f *fakeTool) Paths(context.Context) (map[string]bool, error) {
	if f.pathsErr != nil {
		return nil, f.pathsErr
	}
	out := map[string]bool{}
	for p := range f.snapshot {
		out[p] = true
	}
	return out, nil
}

func (f *fakeTool) Restore(ctx context.Context, paths []string, target string) error {
	if f.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, p := range paths {
		f.restored = append(f.restored, p)
		if err := f.restoreErr[p]; err != nil {
			return err
		}
		src, ok := f.snapshot[p]
		if !ok {
			continue // restic restores nothing, and says nothing, for a path the snapshot does not hold
		}
		if err := copyTree(src, filepath.Join(target, p)); err != nil {
			return err
		}
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		return os.WriteFile(to, raw, 0o644)
	})
}

var tableName = regexp.MustCompile(`^[a-z]+$`)

// makeDB writes a SQLite database with the given tables, each holding rows rows. Table names are fixed by
// the tests and checked, since an identifier cannot be a query parameter.
func makeDB(t *testing.T, path string, rows int, tables ...string) {
	t.Helper()
	for _, name := range tables {
		if !tableName.MatchString(name) {
			t.Fatalf("bad table name %q", name)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// SQLite writes no file until something is stored: a version makes even a database without tables real.
	if _, err := db.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	for _, name := range tables {
		if _, err := db.Exec("CREATE TABLE " + name + "(x TEXT)"); err != nil { // code-gate: ignore[security/sql-built-from-strings]
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < rows; i++ {
			// One transaction per table; a fixture, so one insert per row is fine.
			if _, err := tx.Exec("INSERT INTO "+name+" VALUES(?)", strings.Repeat("r", 200)); err != nil { // code-gate: ignore[security/sql-built-from-strings,algorithm/io-in-loop]
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// env is one test's world: the live data, what the snapshot holds for it, and the state directory.
type env struct {
	t                    *testing.T
	live, snap, stateDir string
}

func newEnv(t *testing.T) *env {
	root := t.TempDir()
	e := &env{t: t, live: filepath.Join(root, "live"), snap: filepath.Join(root, "snap"), stateDir: filepath.Join(root, "state")}
	for _, d := range []string{e.live, e.snap} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) livePath(name string) string { return filepath.Join(e.live, name) }
func (e *env) snapPath(name string) string { return filepath.Join(e.snap, name) }

func TestRunReportsEachEntry(t *testing.T) {
	cases := []struct {
		name string
		kind string
		// setup makes the live entry and fills the fake snapshot; it returns the tool to use.
		setup  func(e *env, live string) *fakeTool
		ok     bool
		prefix string // the start of the entry's message
		rows   int64  // restored rows expected for a database, when > 0
	}{
		{
			name: "database restored and matches the live one", kind: "sqlite", ok: true, prefix: "restored, integrity check ok, 2 tables, 20 rows (live database: 20 rows)", rows: 20,
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, live, 10, "a", "b")
				makeDB(e.t, e.snapPath("db"), 10, "a", "b")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "database restored while the live one is gone", kind: "sqlite", ok: true, prefix: "restored, integrity check ok, 1 table, 3 rows", rows: 3,
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, e.snapPath("db"), 3, "a")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "database with other tables than the live one", kind: "sqlite", prefix: "the restored database has different tables (a) than the live one (a,b)",
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, live, 1, "a", "b")
				makeDB(e.t, e.snapPath("db"), 1, "a")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "database without tables", kind: "sqlite", prefix: "the restored database opens but has no tables",
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, live, 1, "a")
				makeDB(e.t, e.snapPath("db"), 0)
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "database that is not a database", kind: "sqlite", prefix: "the restored database is corrupt",
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, live, 1, "a")
				writeFile(e.t, e.snapPath("db"), strings.Repeat("not sqlite ", 1000))
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "database cut short: a partial restore", kind: "sqlite", prefix: "the restored database is corrupt",
			setup: func(e *env, live string) *fakeTool {
				makeDB(e.t, live, 2000, "a")
				makeDB(e.t, e.snapPath("db"), 2000, "a")
				info, err := os.Stat(e.snapPath("db"))
				if err != nil {
					e.t.Fatal(err)
				}
				if err := os.Truncate(e.snapPath("db"), info.Size()/2); err != nil {
					e.t.Fatal(err)
				}
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("db")}}
			},
		},
		{
			name: "file restored", kind: "file", ok: true, prefix: "restored, 5 bytes",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, live, "hello")
				writeFile(e.t, e.snapPath("f"), "hello")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("f")}}
			},
		},
		{
			name: "file restored empty while the live one is not", kind: "file", prefix: "the restored file is empty but the live one is not",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, live, "hello")
				writeFile(e.t, e.snapPath("f"), "")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("f")}}
			},
		},
		{
			name: "file empty in both", kind: "file", ok: true, prefix: "restored, 0 bytes",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, live, "")
				writeFile(e.t, e.snapPath("f"), "")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("f")}}
			},
		},
		{
			name: "directory restored", kind: "directory", ok: true, prefix: "restored, 2 entries at the top level",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, filepath.Join(live, "x"), "1")
				writeFile(e.t, filepath.Join(e.snapPath("d"), "x"), "1")
				writeFile(e.t, filepath.Join(e.snapPath("d"), "sub", "y"), "2")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("d")}}
			},
		},
		{
			name: "directory restored empty while the live one is not", kind: "directory", prefix: "the restored directory is empty but the live one is not",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, filepath.Join(live, "x"), "1")
				if err := os.MkdirAll(e.snapPath("d"), 0o755); err != nil {
					e.t.Fatal(err)
				}
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("d")}}
			},
		},
		{
			name: "directory restored as a file", kind: "directory", prefix: "the restored directory is empty but the live one is not",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, filepath.Join(live, "x"), "1")
				writeFile(e.t, e.snapPath("d"), "a file")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("d")}}
			},
		},
		{
			name: "missing from the snapshot", kind: "file", prefix: "the snapshot returned nothing for ",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, live, "hello")
				return &fakeTool{snapshot: map[string]string{}}
			},
		},
		{
			name: "restore command fails", kind: "file", prefix: "restore failed: exit status 1",
			setup: func(e *env, live string) *fakeTool {
				writeFile(e.t, live, "hello")
				writeFile(e.t, e.snapPath("f"), "hello")
				return &fakeTool{snapshot: map[string]string{live: e.snapPath("f")}, restoreErr: map[string]error{live: errors.New("exit status 1")}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			live := e.livePath("entry")
			tool := tc.setup(e, live)
			c := &config.Config{StateDir: e.stateDir, Data: []config.Data{{Name: "entry", Path: live, Kind: tc.kind}}}
			checkOne(t, c, tool, tc.ok, tc.prefix, tc.rows)
			assertNoScratchLeft(t, e.stateDir)
		})
	}
}

// checkOne runs a restore test of one entry and checks the returned and the saved report.
func checkOne(t *testing.T, c *config.Config, tool *fakeTool, ok bool, prefix string, rows int64) {
	t.Helper()
	got, err := Run(context.Background(), c, tool, time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("items: %+v", got.Items)
	}
	item := got.Items[0]
	if item.OK != ok || got.OK != ok {
		t.Errorf("ok: item %v, report %v, want %v (%s)", item.OK, got.OK, ok, item.Message)
	}
	if !strings.HasPrefix(item.Message, prefix) {
		t.Errorf("message %q, want it to start with %q", item.Message, prefix)
	}
	if rows > 0 && total(item.Restored) != rows {
		t.Errorf("restored rows %v, want %d", item.Restored, rows)
	}
	saved := readReport(t, c)
	if saved.OK != got.OK || len(saved.Items) != 1 || saved.Items[0].Message != item.Message || saved.Items[0].OK != item.OK {
		t.Errorf("saved report %+v differs from the returned one %+v", saved, got)
	}
	if !saved.Time.Equal(got.Time) {
		t.Errorf("saved time %v, want %v", saved.Time, got.Time)
	}
}

func readReport(t *testing.T, c *config.Config) audit.RestoreTest {
	t.Helper()
	raw, err := os.ReadFile(audit.RestoreTestFile(c))
	if err != nil {
		t.Fatalf("the report was not saved: %v", err)
	}
	var r audit.RestoreTest
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("the saved report is not JSON: %v", err)
	}
	return r
}

func assertNoScratchLeft(t *testing.T, stateDir string) {
	t.Helper()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), "restore-test-") {
			t.Errorf("the temporary directory %s was left behind", en.Name())
		}
	}
}

// One bad entry fails the whole test; the good ones are still reported as good.
func TestRunOneFailureFailsTheReport(t *testing.T) {
	e := newEnv(t)
	good, bad := e.livePath("good"), e.livePath("bad")
	writeFile(t, good, "data")
	writeFile(t, bad, "data")
	writeFile(t, e.snapPath("good"), "data")
	tool := &fakeTool{snapshot: map[string]string{good: e.snapPath("good")}}
	c := &config.Config{StateDir: e.stateDir, Data: []config.Data{
		{Name: "good", Path: good, Kind: "file"},
		{Name: "bad", Path: bad, Kind: "file"},
	}}
	got, err := Run(context.Background(), c, tool, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.OK {
		t.Fatalf("the report is OK with an entry missing: %+v", got)
	}
	if !got.Items[0].OK || got.Items[1].OK {
		t.Errorf("items: %+v", got.Items)
	}
	if readReport(t, c).OK {
		t.Error("the saved report says OK")
	}
}

// A restore that never finishes ends with the context, and the entry fails.
func TestRunTimeout(t *testing.T) {
	e := newEnv(t)
	live := e.livePath("f")
	writeFile(t, live, "data")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c := &config.Config{StateDir: e.stateDir, Data: []config.Data{{Name: "f", Path: live, Kind: "file"}}}
	got, err := Run(ctx, c, &fakeTool{snapshot: map[string]string{live: live}, hang: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.OK || !strings.Contains(got.Items[0].Message, context.DeadlineExceeded.Error()) {
		t.Errorf("got %+v, want a failed entry that names the deadline", got)
	}
	assertNoScratchLeft(t, e.stateDir)
}

// When the snapshot cannot be listed there is no report: Run returns the error, and an earlier report stays.
func TestRunCannotListTheSnapshot(t *testing.T) {
	e := newEnv(t)
	c := &config.Config{StateDir: e.stateDir, Data: []config.Data{{Name: "f", Path: e.livePath("f"), Kind: "file"}}}
	writeFile(t, audit.RestoreTestFile(c), `{"ok":true}`)
	_, err := Run(context.Background(), c, &fakeTool{pathsErr: errors.New("repository locked")}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "repository locked") {
		t.Fatalf("err %v, want the listing error", err)
	}
	if !readReport(t, c).OK {
		t.Error("the earlier report was overwritten")
	}
	assertNoScratchLeft(t, e.stateDir)
}

func TestRunStateDirCannotBeMade(t *testing.T) {
	e := newEnv(t)
	blocker := filepath.Join(e.live, "file")
	writeFile(t, blocker, "x")
	c := &config.Config{StateDir: filepath.Join(blocker, "state")}
	if _, err := Run(context.Background(), c, &fakeTool{}, time.Now()); err == nil {
		t.Fatal("Run succeeded with a state directory under a file")
	}
}

// With [db_copies] set, a database is looked for as its consistent copy, not as the live file.
func TestRunUsesTheDatabaseCopy(t *testing.T) {
	e := newEnv(t)
	live := e.livePath("app.db")
	makeDB(t, live, 4, "a")
	makeDB(t, e.snapPath("copy"), 4, "a")
	c := &config.Config{StateDir: e.stateDir, Data: []config.Data{{Name: "app", Path: live, Kind: "sqlite"}}}
	c.DBCopies.Dir = filepath.Join(e.live, "copies")
	want := filepath.Join(c.DBCopies.Dir, "app.db")
	tool := &fakeTool{snapshot: map[string]string{want: e.snapPath("copy")}}
	got, err := Run(context.Background(), c, tool, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !got.OK || len(tool.restored) != 1 || tool.restored[0] != want {
		t.Errorf("got %+v, restored %v, want %s restored", got, tool.restored, want)
	}
}

// A path given through a symbolic link, stored resolved in the snapshot, is restored by its resolved path.
func TestRunFollowsASymlinkTheSnapshotResolved(t *testing.T) {
	e := newEnv(t)
	real := e.livePath("real.txt")
	writeFile(t, real, "data")
	link := e.livePath("link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, e.snapPath("f"), "data")
	tool := &fakeTool{snapshot: map[string]string{resolved: e.snapPath("f")}}
	c := &config.Config{StateDir: e.stateDir, Data: []config.Data{{Name: "f", Path: link, Kind: "file"}}}
	got, err := Run(context.Background(), c, tool, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !got.OK || len(tool.restored) != 1 || tool.restored[0] != resolved {
		t.Errorf("got %+v, restored %v, want %s", got, tool.restored, resolved)
	}
}

func TestCount(t *testing.T) {
	for _, tc := range []struct {
		n    int
		word string
		want string
	}{
		{1, "table", "1 table"},
		{0, "table", "0 tables"},
		{3, "entry", "3 entries"},
		{1, "entry", "1 entry"},
	} {
		if got := count(tc.n, tc.word); got != tc.want {
			t.Errorf("count(%d, %q) = %q, want %q", tc.n, tc.word, got, tc.want)
		}
	}
}
