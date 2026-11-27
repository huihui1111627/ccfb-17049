package kv

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"buoykv/cmpkv"
)

func tempDB(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "test.bkv")
	db, err := Open(p, Config{NoSync: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return db, p
}

func TestPutGet(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()

	for i := 0; i < 500; i++ {
		k := []byte{byte(i >> 8), byte(i)}
		if err := db.Update(func(tx *WriteTx) error {
			return tx.Put(k, []byte{byte(i), byte(i + 1)})
		}); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	if err := db.View(func(tx *ReadTx) error {
		for i := 0; i < 500; i++ {
			k := []byte{byte(i >> 8), byte(i)}
			v, ok, err := tx.Get(k)
			if err != nil || !ok || len(v) != 2 || v[0] != byte(i) {
				t.Fatalf("get %d: ok=%v v=%v err=%v", i, ok, v, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReopen(t *testing.T) {
	db, p := tempDB(t)
	for i := 0; i < 300; i++ {
		if err := db.Update(func(tx *WriteTx) error {
			return tx.Put([]byte{byte(i >> 8), byte(i)}, []byte("v"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(p, Config{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if err := db2.View(func(tx *ReadTx) error {
		n, err := tx.Count()
		if err != nil {
			return err
		}
		if n != 300 {
			t.Fatalf("count after reopen = %d, want 300", n)
		}
		for i := 0; i < 300; i++ {
			if _, ok, _ := tx.Get([]byte{byte(i >> 8), byte(i)}); !ok {
				t.Fatalf("key %d missing after reopen", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestComparatorMismatch(t *testing.T) {
	db, p := tempDB(t)
	if err := db.Update(func(tx *WriteTx) error { return tx.Put([]byte("a"), []byte("1")) }); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(p, Config{NoSync: true, Comparator: cmpkv.Numeric{}}); err == nil {
		t.Fatal("expected comparator mismatch error")
	}
}

func TestPrefixCount(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	keys := []string{"apple", "app", "apply", "banana", "apricot", "applet"}
	if err := db.Update(func(tx *WriteTx) error {
		for _, k := range keys {
			if err := tx.Put([]byte(k), []byte("x")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *ReadTx) error {
		got, err := tx.PrefixCount([]byte("app"))
		if err != nil {
			return err
		}
		if got != 4 { // app, apple, applet, apply
			t.Fatalf("prefix count = %d, want 4", got)
		}
		// 与逐个计数对照
		var manual uint64
		if err := tx.ScanPrefix([]byte("app"), func(_, _ []byte) bool { manual++; return true }); err != nil {
			return err
		}
		if manual != got {
			t.Fatalf("prefix %d != scan %d", got, manual)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 回归：跨多叶子的前缀扫描，当起点叶子的首个键早于前缀时，扫描
	// 不得提前中止（历史 bug：叶子内不匹配键错误地终止了整叶扫描）。
	if err := db.Update(func(tx *WriteTx) error {
		for i := 0; i < 2000; i++ {
			if err := tx.Put([]byte(fmt.Sprintf("sensor/%04d/temp", i)), []byte("x")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *ReadTx) error {
		var n uint64
		if err := tx.ScanPrefix([]byte("sensor/004"), func(_, _ []byte) bool { n++; return true }); err != nil {
			return err
		}
		pc, err := tx.PrefixCount([]byte("sensor/004"))
		if err != nil {
			return err
		}
		if n != 10 || n != pc {
			t.Fatalf("sensor/004 scan=%d prefixcount=%d, want 10", n, pc)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteAndReuse(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	for i := 0; i < 200; i++ {
		if err := db.Update(func(tx *WriteTx) error {
			return tx.Put([]byte{byte(i >> 8), byte(i)}, make([]byte, 64))
		}); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := db.Snapshot()
	totalBefore := before.TotalPages
	for i := 0; i < 200; i++ {
		if err := db.Update(func(tx *WriteTx) error {
			_, err := tx.Delete([]byte{byte(i >> 8), byte(i)})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.View(func(tx *ReadTx) error {
		n, _ := tx.Count()
		if n != 0 {
			t.Fatalf("count after delete = %d", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, _ := db.Snapshot()
	// 没有长读者时，空闲页应被复用，文件不应无限膨胀。
	if after.TotalPages > totalBefore+8 {
		t.Fatalf("file grew from %d to %d pages despite no readers", totalBefore, after.TotalPages)
	}
	if after.FreeCount+after.PendingCount == 0 {
		t.Fatal("expected free/pending pages after deleting all keys")
	}
}

func TestReadersPinOldVersions(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	if err := db.Update(func(tx *WriteTx) error { return tx.Put([]byte("k"), []byte("v1")) }); err != nil {
		t.Fatal(err)
	}
	rtx, err := db.BeginRead()
	if err != nil {
		t.Fatal(err)
	}
	defer rtx.Close()
	for i := 0; i < 5; i++ {
		if err := db.Update(func(tx *WriteTx) error { return tx.Put([]byte("k"), []byte{'v', byte('2' + i)}) }); err != nil {
			t.Fatal(err)
		}
	}
	v, ok, _ := rtx.Get([]byte("k"))
	if !ok || string(v) != "v1" {
		t.Fatalf("old reader saw %q, want v1", v)
	}
	st, _ := db.Snapshot()
	if st.PendingCount == 0 {
		t.Fatal("expected pending pages while old reader is open")
	}
	rtx.Close()
	st, _ = db.Snapshot()
	if st.PendingCount != 0 {
		t.Fatalf("pending pages remain after reader close: %d", st.PendingCount)
	}
}

func TestCommitInfoPagesCopied(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	// 先造一棵多层树。
	if err := db.Update(func(tx *WriteTx) error {
		for i := 0; i < 2000; i++ {
			if err := tx.Put([]byte{byte(i >> 16), byte(i >> 8), byte(i)}, make([]byte, 32)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hist := db.History()
	last := hist[len(hist)-1]
	if len(last.NewPages) == 0 {
		t.Fatal("commit wrote no pages")
	}
	// 单键更新复制的页数应约等于树高（每层一页）。
	if err := db.Update(func(tx *WriteTx) error {
		return tx.Put([]byte{0, 0, 1}, []byte("zz"))
	}); err != nil {
		t.Fatal(err)
	}
	st, _ := db.Snapshot()
	if st.TreeHeight < 2 {
		t.Fatalf("expected multi-level tree, height=%d", st.TreeHeight)
	}
	last = db.History()[len(db.History())-1]
	if len(last.NewPages) < st.TreeHeight {
		t.Fatalf("single-key update copied %d pages, expected at least height %d", len(last.NewPages), st.TreeHeight)
	}
	t.Logf("height=%d single-key commit newPages=%d freed=%d", st.TreeHeight, len(last.NewPages), len(last.FreedPages))
}

func TestEachOrder(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	if err := db.Update(func(tx *WriteTx) error {
		for _, k := range []string{"d", "a", "c", "b", "e"} {
			if err := tx.Put([]byte(k), nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.View(func(tx *ReadTx) error {
		return tx.Each(func(k, _ []byte) bool { got += string(k); return true })
	}); err != nil {
		t.Fatal(err)
	}
	if got != "abcde" {
		t.Fatalf("order = %q, want abcde", got)
	}
}

func TestLocate(t *testing.T) {
	db, _ := tempDB(t)
	defer db.Close()
	if err := db.Update(func(tx *WriteTx) error {
		if err := tx.Put([]byte("k1"), []byte("v")); err != nil {
			return err
		}
		for i := 0; i < 500; i++ {
			if err := tx.Put([]byte{byte(i >> 8), byte(i)}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *ReadTx) error {
		leaf, path, ok, err := tx.Locate([]byte{0x01, 0x00})
		if err != nil || !ok {
			t.Fatalf("locate: ok=%v err=%v", ok, err)
		}
		if path[len(path)-1] != leaf {
			t.Fatal("path does not end at leaf")
		}
		if path[0] != tx.Root() {
			t.Fatal("path does not start at root")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
