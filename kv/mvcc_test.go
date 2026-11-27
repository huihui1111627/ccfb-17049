package kv

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// TestMVCCConcurrent 验证高并发下的快照隔离：读者在快照打开时记录若干
// 键的值，之后写线程持续修改，读者在同一快照内反复读到的必须始终是
// 打开那一刻的值。
func TestMVCCConcurrent(t *testing.T) {
	dir := t.TempDir()
	db, _ := Open(dir+"/m.bkv", Config{NoSync: true})
	defer db.Close()
	const K = 100
	stop := make(chan struct{})
	var fails atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx, err := db.BeginRead()
				if err != nil {
					fails.Add(1)
					return
				}
				snap := make([]string, K)
				present := make([]bool, K)
				for k := 0; k < K; k++ {
					if v, ok, _ := tx.Get([]byte{byte(k)}); ok {
						snap[k], present[k] = string(v), true
					}
				}
				for j := 0; j < 5; j++ {
					for k := 0; k < K; k += 17 {
						v, ok, _ := tx.Get([]byte{byte(k)})
						if present[k] {
							if !ok || string(v) != snap[k] {
								fails.Add(1)
							}
						} else if ok {
							fails.Add(1)
						}
					}
				}
				tx.Close()
			}
		}()
	}
	for i := 0; i < 1500; i++ {
		ki := i % K
		if err := db.Update(func(tx *WriteTx) error {
			if i%7 == 0 {
				_, _ = tx.Delete([]byte{byte(ki)})
				return nil
			}
			return tx.Put([]byte{byte(ki)}, []byte(fmt.Sprintf("v%d", i)))
		}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if f := fails.Load(); f != 0 {
		t.Fatalf("%d MVCC violations under concurrency", f)
	}
}
