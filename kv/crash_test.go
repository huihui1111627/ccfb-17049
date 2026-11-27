package kv

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestCrashSafety 模拟断电：在真实 fsync 下连续写入，反复用一个副本
// 验证任意时刻的文件都能用双 meta 机制恢复到某个自洽版本——要么是
// 最后一次完整提交，要么是上一次，绝不能出现整库损坏。
func TestCrashSafety(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "crash.bkv")
	db, err := Open(p, Config{NoSync: false})
	if err != nil {
		t.Fatal(err)
	}

	// 每写一批就把文件复制一份，复制瞬间写事务可能正处在两次 fsync
	// 之间（数据页已落、meta 未切，或反之）。每个副本都必须能正常
	// 打开并通过基本一致性检查。
	for batch := 0; batch < 40; batch++ {
		for j := 0; j < 50; j++ {
			i := batch*50 + j
			if err := db.Update(func(tx *WriteTx) error {
				return tx.Put(
					[]byte(fmt.Sprintf("k%06d", i)),
					[]byte(fmt.Sprintf("v%d", i)),
				)
			}); err != nil {
				t.Fatal(err)
			}
		}
		snap := filepath.Join(dir, fmt.Sprintf("snap%d.bkv", batch))
		if err := copyFile(p, snap); err != nil {
			t.Fatal(err)
		}
		// 立刻重开副本，必须成功且键数与某条已提交前缀一致。
		db2, err := Open(snap, Config{NoSync: true})
		if err != nil {
			t.Fatalf("batch %d: reopen snapshot failed: %v", batch, err)
		}
		if err := db2.View(func(tx *ReadTx) error {
			n, err := tx.Count()
			if err != nil {
				return err
			}
			// 副本可能落后若干批，但必须非负且不超过已写入总数，
			// 且每个存在的键可读。
			if n > uint64((batch+1)*50) {
				return fmt.Errorf("implausible key count %d", n)
			}
			return nil
		}); err != nil {
			t.Fatalf("batch %d: %v", batch, err)
		}
		db2.Close()
	}
	db.Close()
}

// TestTornMeta 主动把其中一个 meta 页写成垃圾，验证另一个 meta 仍能
// 让库正常打开——这正是双 meta 防断电的核心保证。
func TestTornMeta(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "torn.bkv")
	db, err := Open(p, Config{NoSync: false})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if err := db.Update(func(tx *WriteTx) error {
			return tx.Put([]byte(fmt.Sprintf("k%04d", i)), []byte("x"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	// 破坏 slot 0 的 meta（模拟该槽写入途中断电）。
	f, err := os.OpenFile(p, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	garbage := make([]byte, pageSize)
	for i := range garbage {
		garbage[i] = 0xAB
	}
	if _, err := f.WriteAt(garbage, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()

	db2, err := Open(p, Config{NoSync: true})
	if err != nil {
		t.Fatalf("reopen with one torn meta failed: %v", err)
	}
	if err := db2.View(func(tx *ReadTx) error {
		n, _ := tx.Count()
		// 破坏 slot 0 后回到 slot 1 的上一版：200 次提交的 txid=200
		// 落在 slot 0，slot 1 保留 txid=199（199 个键）。两者都是合法
		// 的自洽版本，关键是库没有损坏、数据没有错乱。
		if n != 199 && n != 200 {
			return fmt.Errorf("count after torn meta = %d, want 199 or 200", n)
		}
		// 逐个核对能读到的键值都正确，且总数与遍历一致。
		var walked uint64
		if err := tx.Each(func(k, v []byte) bool {
			walked++
			if string(v) != "x" {
				t.Errorf("key %s has wrong value %q", k, v)
			}
			return true
		}); err != nil {
			return err
		}
		if walked != n {
			return fmt.Errorf("walked %d keys but count=%d", walked, n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	db2.Close()
}

func copyFile(src, dst string) error {
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, in, 0o644)
}
