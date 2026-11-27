package inspect

import (
	"encoding/binary"
	"hash/crc64"
	"os"
	"path/filepath"
	"testing"

	"buoykv/kv"
)

// fixChecksum 用检查器同款 CRC 算法重算单页校验和，写回 crc 字段。
func fixChecksum(b []byte) {
	h := crc64.New(crcTable)
	h.Write(b[:8])
	h.Write(b[16:])
	binary.LittleEndian.PutUint64(b[8:], h.Sum64())
}

// 检查器必须独立于主库的读写逻辑，但测试可以用主库准备一个合法基底
// 文件；真正的核对全部由本包 CheckBytes 完成。
func buildHealthyFile(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "x.bkv")
	db, err := kv.Open(p, kv.Config{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *kv.WriteTx) error {
		for i := 0; i < 1000; i++ {
			key := []byte{byte(i >> 8), byte(i)}
			if err := tx.Put(key, []byte("value")); err != nil {
				return err
			}
		}
		// 删掉一部分键，确保产生可复用的 free 页。
		for i := 0; i < 1000; i += 3 {
			if _, err := tx.Delete([]byte{byte(i >> 8), byte(i)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCheckBytesHealthy(t *testing.T) {
	data := buildHealthyFile(t)
	rep, err := CheckBytes(data, "healthy")
	if err != nil {
		t.Fatalf("healthy file reported errors: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("expected clean report, got %v", rep.Errors)
	}
	if len(rep.TreePages) == 0 {
		t.Fatal("no tree pages found")
	}
	if uint64(len(rep.Classes)) != rep.TotalPages {
		t.Fatalf("classified %d pages but total=%d", len(rep.Classes), rep.TotalPages)
	}
	for id, c := range rep.Classes {
		if c == ClassOrphan || c == ClassCorrupt {
			t.Fatalf("page %d unexpectedly %s", id, c)
		}
	}
	// 每个非根树页恰好被引用一次，根零引用。
	for id := range rep.TreePages {
		if id == rep.Current.Root {
			if rep.RefCount[id] != 0 {
				t.Fatalf("root %d has %d refs", id, rep.RefCount[id])
			}
			continue
		}
		if rep.RefCount[id] != 1 {
			t.Fatalf("tree page %d has %d parent refs, want 1", id, rep.RefCount[id])
		}
	}
}

func TestDetectsBadChecksum(t *testing.T) {
	data := buildHealthyFile(t)
	rep0, _ := CheckBytes(data, "base")
	var treeID uint64
	for id := range rep0.TreePages {
		if id != rep0.Current.Root {
			treeID = id
			break
		}
	}
	corrupt := append([]byte(nil), data...)
	corrupt[treeID*pageSize+100] ^= 0xFF
	rep, err := CheckBytes(corrupt, "corrupt")
	if err == nil || rep.OK() {
		t.Fatal("expected checksum corruption to be detected")
	}
}

func TestDetectsReachableFreedPage(t *testing.T) {
	// 制造"已释放页（free 或 pending）同时被树引用"的矛盾：把某分支
	// 的第一个孩子指针改成一个当前在空闲清单里的页号。检查器必须报出
	// 该页仍被树引用。
	data := buildHealthyFile(t)
	rep0, _ := CheckBytes(data, "base")
	var freedID uint64
	for id := range rep0.FreePages {
		freedID = id
		break
	}
	if freedID == 0 {
		for id := range rep0.Pending {
			freedID = id
			break
		}
	}
	var branchID uint64
	for id := range rep0.TreePages {
		if uint16(data[id*pageSize])|uint16(data[id*pageSize+1])<<8 == pageBranch {
			branchID = id
			break
		}
	}
	if freedID == 0 || branchID == 0 {
		t.Skip("test fixture lacks a freed page or branch page")
	}
	bad := append([]byte(nil), data...)
	// 分支页体：前 8 字节子树计数，之后是孩子页号数组。改第一个孩子。
	base := branchID*pageSize + uint64(pageHeaderSize) + 8
	put64(bad[base:], freedID)
	fixChecksum(bad[branchID*pageSize:]) // 让 CRC 通过，只暴露逻辑矛盾
	rep, err := CheckBytes(bad, "badref")
	if err == nil || rep.OK() {
		t.Fatal("expected reachable-freed-page contradiction to be detected")
	}
}

func TestRejectsMisalignedFile(t *testing.T) {
	data := buildHealthyFile(t)
	if _, err := CheckBytes(append(data, 0x7f), "badsize"); err == nil {
		t.Fatal("expected error for non-page-aligned file")
	}
}

func put64(b []byte, v uint64) {
	for i := 0; i < 8; i++ {
		b[i] = byte(v >> (8 * i))
	}
}
