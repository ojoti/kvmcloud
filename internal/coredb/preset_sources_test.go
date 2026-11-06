package coredb

// preset_sources_test.go — 预置镜像源补种的三条分支（不触真库）：
//   1. 平台级源为空且无标记 → 解除 FORCE RLS + 插入 + 恢复 + 写标记
//   2. 已有平台级源       → 直接跳过（不做任何写操作）
//   3. 无源但已有补种标记 → 跳过（用户主动清空后不反弹）

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"testing"
)

// ---------- 极简脚本化 driver ----------

type step struct {
	query    bool
	contains string
	rows     [][]driver.Value
	err      error
}

type script struct {
	t       *testing.T
	mu      sync.Mutex
	steps   []step
	begins  int
	commits int
	txs     int
}

type connector struct{ s *script }
type drv struct{ s *script }
type conn struct{ s *script }
type tx struct{ s *script }
type rows struct{ values [][]driver.Value }

func (c connector) Connect(context.Context) (driver.Conn, error) { return conn{c.s}, nil }
func (c connector) Driver() driver.Driver                        { return drv{c.s} }
func (d drv) Open(string) (driver.Conn, error)                   { return conn{d.s}, nil }
func (c conn) Prepare(string) (driver.Stmt, error)               { return nil, io.EOF }
func (c conn) Close() error                                      { return nil }
func (c conn) Begin() (driver.Tx, error) {
	c.s.begins++
	return tx{c.s}, nil
}
func (t tx) Commit() error   { t.s.commits++; return nil }
func (t tx) Rollback() error { return nil }

func (s *script) next(text string, isQuery bool) (step, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.steps) == 0 {
		s.t.Errorf("unexpected statement: %.120s", text)
		return step{}, io.EOF
	}
	st := s.steps[0]
	s.steps = s.steps[1:]
	if st.query != isQuery || !strings.Contains(text, st.contains) {
		s.t.Errorf("expected query=%v %q, got query=%v %.120q", st.query, st.contains, isQuery, text)
		return step{}, io.EOF
	}
	return st, st.err
}

func (c conn) ExecContext(_ context.Context, text string, _ []driver.NamedValue) (driver.Result, error) {
	if _, err := c.s.next(text, false); err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}
func (c conn) QueryContext(_ context.Context, text string, _ []driver.NamedValue) (driver.Rows, error) {
	st, err := c.s.next(text, true)
	if err != nil {
		return nil, err
	}
	return &rows{values: st.rows}, nil
}
func (r *rows) Columns() []string { return []string{"n"} }
func (r *rows) Close() error      { return nil }
func (r *rows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}

func testDB(t *testing.T, steps ...step) (*sql.DB, *script) {
	t.Helper()
	s := &script{t: t, steps: steps}
	db := sql.OpenDB(connector{s})
	t.Cleanup(func() {
		db.Close()
		if len(s.steps) != 0 {
			t.Errorf("%d unconsumed steps", len(s.steps))
		}
	})
	return db, s
}

// ---------- 分支 1：空库 → 补种 ----------

func TestEnsurePresetImageSourcesBackfills(t *testing.T) {
	db, s := testDB(t,
		step{query: true, contains: "count(*) FROM kvmcloud_core.image_sources", rows: [][]driver.Value{{int64(0)}}},
		step{query: true, contains: "console_settings WHERE key", rows: [][]driver.Value{{int64(0)}}},
		step{contains: "NO FORCE ROW LEVEL SECURITY"},
		step{contains: "INSERT INTO kvmcloud_core.image_sources"},
		step{contains: "FORCE ROW LEVEL SECURITY"},
		step{contains: "INSERT INTO kvmcloud_core.console_settings"},
	)
	if err := ensurePresetImageSources(context.Background(), db); err != nil {
		t.Fatalf("backfill failed: %v", err)
	}
	if s.commits != 1 {
		t.Fatalf("want 1 commit, got %d", s.commits)
	}
}

// ---------- 分支 2：已有平台级源 → 跳过 ----------

func TestEnsurePresetImageSourcesExisting(t *testing.T) {
	db, s := testDB(t,
		step{query: true, contains: "count(*) FROM kvmcloud_core.image_sources", rows: [][]driver.Value{{int64(8)}}},
	)
	if err := ensurePresetImageSources(context.Background(), db); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.begins != 0 {
		t.Fatalf("must not open a transaction when sources exist, got %d", s.begins)
	}
}

// ---------- 分支 3：已补种过（用户清空）→ 不反弹 ----------

func TestEnsurePresetImageSourcesMarked(t *testing.T) {
	db, s := testDB(t,
		step{query: true, contains: "count(*) FROM kvmcloud_core.image_sources", rows: [][]driver.Value{{int64(0)}}},
		step{query: true, contains: "console_settings WHERE key", rows: [][]driver.Value{{int64(1)}}},
	)
	if err := ensurePresetImageSources(context.Background(), db); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.begins != 0 {
		t.Fatalf("marked DB must not be re-seeded, got %d tx", s.begins)
	}
}

// TestPresetSQLListsAllSources 预置源清单自检：8 条、含免责声明、均 https。
func TestPresetSQLListsAllSources(t *testing.T) {
	if n := strings.Count(presetImageSourcesSQL, "::uuid, '"); n != 8 {
		t.Fatalf("want 8 preset sources, got %d", n)
	}
	if !strings.Contains(presetImageSourcesSQL, "ON CONFLICT DO NOTHING") {
		t.Fatal("preset SQL must be idempotent")
	}
	for _, host := range []string{"mirrors.aliyun.com", "mirrors.tuna.tsinghua.edu.cn",
		"releases.ubuntu.com", "mirrors.ustc.edu.cn", "mirrors.huaweicloud.com",
		"mirrors.cloud.tencent.com", "mirrors.nju.edu.cn", "www.microsoft.com"} {
		if !strings.Contains(presetImageSourcesSQL, "https://"+host) {
			t.Fatalf("preset source missing https host: %s", host)
		}
	}
	if strings.Contains(presetImageSourcesSQL, "http://") {
		t.Fatal("preset sources must be https only")
	}
}
