// Command accept 是 buoykv 的交付验收程序。
//
// 它做三件事：
//
//  1. 用固定种子跑几十万次随机 Put/Get/Delete；
//  2. 每 1000 次操作后，用独立的 inspect 包（不经过库代码）直接解析
//     文件，核对页引用关系、空闲清单和全页覆盖；
//  3. 全程维持几十个并发读者，每个读者抓一个快照后反复读，核对自己
//     读到的始终是打开那一刻的版本（MVCC 快照隔离）。
//
// 全部通过才以退出码 0 结束。
package main

import (
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"buoykv/inspect"
	"buoykv/kv"
)

func main() {
	var (
		ops        = flag.Int("ops", 300000, "随机操作总数")
		checkEvery = flag.Int("check-every", 1000, "每多少次操作跑一次独立检查")
		readers    = flag.Int("readers", 32, "并发读者数")
		keySpace   = flag.Int("keys", 2000, "随机键空间大小")
		seed       = flag.Int64("seed", 20261128, "固定随机种子")
		path       = flag.String("path", "", "数据库文件路径（默认临时目录）")
		noSync     = flag.Bool("nosync", false, "跳过 fsync（仅压力测试加速；崩溃安全性由单独的断电测试覆盖）")
	)
	flag.Parse()

	dir, err := os.MkdirTemp("", "buoykv-accept-")
	must(err)
	if *path == "" {
		*path = filepath.Join(dir, "accept.bkv")
	}
	defer os.RemoveAll(dir)

	db, err := kv.Open(*path, kv.Config{NoSync: *noSync})
	must(err)

	// 权威镜像 + 逐键版本历史。
	//
	// mirror 保存每个键的当前已提交值（供已提交读和计数核对）；
	// keyHist[k] 保存键 k 按 txid 排序的历次取值，value=nil 表示删除。
	// 读者抓快照后读某个键时，只在该键的历史里二分定位不晚于快照
	// txid 的最后一条，复杂度 O(log 每键历史)，避免全量镜像重建的
	// 平方级开销。所有访问都在 mirrorMu 下，与写线程无竞争。
	type keyRev struct {
		txid  uint64
		value []byte
	}
	var mirrorMu sync.Mutex
	cond := sync.NewCond(&mirrorMu)
	mirror := make([][]byte, *keySpace)
	keyHist := make([][]keyRev, *keySpace)
	// committedVer 是 journal 已经覆盖到的最高版本号。写线程在做库提交
	// 之前先 reservedVer++ 预留版本，提交成功后再把变更写进 journal 并
	// 推进 committedVer、唤醒等待的读者。读者若发现自己的 txid 还没被
	// journal 覆盖，就在 cond 上等待——保证它对照的 journal 一定包含
	// 该快照，从根上消除"库已提交、journal 未登记"的窗口。
	var committedVer uint64
	var reservedVer uint64
	key := func(i int) []byte {
		// 三字节定长键，保证 2000 个键互不相同且字节序与数值序一致。
		return []byte{byte(i >> 16), byte(i >> 8), byte(i)}
	}
	// waitForVersion 阻塞直到 journal 覆盖到 txid。调用方不得持锁。
	waitForVersion := func(txid uint64) {
		mirrorMu.Lock()
		for committedVer < txid {
			cond.Wait()
		}
		mirrorMu.Unlock()
	}
	// valueAt 返回键 ki 在版本 txid 时的已提交值；nil 表示当时不存在。
	// 调用方必须持 mirrorMu，且已通过 waitForVersion 确认版本可见。
	valueAt := func(ki int, txid uint64) []byte {
		hist := keyHist[ki]
		// 找最后一个 rev.txid <= txid。
		lo, hi := 0, len(hist)
		for lo < hi {
			m := (lo + hi) / 2
			if hist[m].txid <= txid {
				lo = m + 1
			} else {
				hi = m
			}
		}
		if lo == 0 {
			return nil
		}
		return hist[lo-1].value
	}
	// beginCommit/recordChange/endCommit 协调一次写事务的版本登记。
	type change struct {
		key   int
		value []byte
	}
	beginCommit := func() uint64 {
		mirrorMu.Lock()
		reservedVer++
		v := reservedVer
		mirrorMu.Unlock()
		return v
	}
	recordChange := func(changes *[]change, ki int, v []byte) {
		*changes = append(*changes, change{key: ki, value: v})
	}
	// publishCommit 在库提交成功后登记该版本并唤醒等待的读者。
	publishCommit := func(txid uint64, changes []change) {
		mirrorMu.Lock()
		for _, ch := range changes {
			mirror[ch.key] = ch.value
			keyHist[ch.key] = append(keyHist[ch.key], keyRev{
				txid:  txid,
				value: append([]byte(nil), ch.value...),
			})
		}
		committedVer = txid
		cond.Broadcast()
		mirrorMu.Unlock()
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var readerFailures atomic.Int64
	var readerReads atomic.Uint64

	// 并发读者：每个读者周期性抓新快照。打开快照时只在 journal 锁内
	// 解析一次固定样本键的预期值（避免每次点查都抢全局锁），随后在
	// 快照存活期间反复读同一批键，验证两件事：
	//   1. 与 journal 中该版本的预期值逐键相等（MVCC 版本正确）；
	//   2. 同一快照重复读结果恒定（快照稳定，写事务不影响旧版本）。
	//
	// 快照刻意做得短而频繁：尽快 Close 让它钉住的旧版本页进入复用池，
	// 避免长寿命读者让文件随写入线性膨胀（那是真实长读者的预期代价，
	// 但不该出现在验收的稳态测量里）。
	const sampleN = 32
	const stableRounds = 3
	for w := 0; w < *readers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(*seed + int64(id)*7919))
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx, err := db.BeginRead()
				if err != nil {
					readerFailures.Add(1)
					fmt.Fprintf(os.Stderr, "reader %d begin: %v\n", id, err)
					return
				}
				version := uint64(tx.TxID())
				waitForVersion(version)

				// 选一批固定样本键，一次性解析预期值和快照基线。
				sampleKeys := make([]int, sampleN)
				expected := make([][]byte, sampleN)
				baselineVal := make([][]byte, sampleN)
				baselineOK := make([]bool, sampleN)
				mirrorMu.Lock()
				for j := range sampleKeys {
					ki := rng.Intn(*keySpace)
					sampleKeys[j] = ki
					expected[j] = valueAt(ki, version)
				}
				mirrorMu.Unlock()
				for j, ki := range sampleKeys {
					v, ok, e := tx.Get(key(ki))
					if e != nil {
						readerFailures.Add(1)
						fmt.Fprintf(os.Stderr, "reader %d baseline get: %v\n", id, e)
						tx.Close()
						return
					}
					baselineOK[j], baselineVal[j] = ok, v
					// 与 journal 预期对照。
					want := expected[j]
					if want == nil {
						if ok {
							readerFailures.Add(1)
							fmt.Fprintf(os.Stderr, "reader %d v%d: key %d should be absent, got %q\n",
								id, version, ki, v)
						}
					} else if !ok || string(v) != string(want) {
						readerFailures.Add(1)
						fmt.Fprintf(os.Stderr, "reader %d v%d: key %d got %q want %q\n",
							id, version, ki, v, want)
					}
					readerReads.Add(1)
				}

				// 快照稳定期：重复读同一批键，必须与基线完全一致。
				for round := 0; round < stableRounds; round++ {
					for j, ki := range sampleKeys {
						v, ok, e := tx.Get(key(ki))
						if e != nil {
							readerFailures.Add(1)
							fmt.Fprintf(os.Stderr, "reader %d get: %v\n", id, e)
							tx.Close()
							return
						}
						if ok != baselineOK[j] || (ok && string(v) != string(baselineVal[j])) {
							readerFailures.Add(1)
							fmt.Fprintf(os.Stderr, "reader %d v%d: SNAPSHOT UNSTABLE key %d\n",
								id, version, ki)
						}
						readerReads.Add(1)
					}
				}
				if err := tx.Close(); err != nil {
					readerFailures.Add(1)
					fmt.Fprintf(os.Stderr, "reader %d close: %v\n", id, err)
					return
				}
			}
		}(w)
	}

	rng := rand.New(rand.NewSource(*seed))
	start := time.Now()
	lastCheck := start

	// writeVer 是写线程自维护的已提交版本号。写线程是单线程的，库的
	// txid 从 0 开始、每成功一次写提交严格 +1（读操作不推进），因此这个
	// 计数器与库里的 txid 必然相等，无需再开一个 View 去间接读取，
	// 也就杜绝了取版本与登记之间的错位。
	for i := 1; i <= *ops; i++ {
		ki := rng.Intn(*keySpace)
		// 版本号只在真正要写时预留，只读分支不预留，保证
		// reservedVer 与库实际 txid 始终一一对应。
		var changes []change
		var ver uint64
		reserved := false
		switch rng.Intn(10) {
		case 0, 1, 2: // 30% 删除
			ver = beginCommit()
			reserved = true
			err := db.Update(func(tx *kv.WriteTx) error {
				_, e := tx.Delete(key(ki))
				return e
			})
			must(err)
			recordChange(&changes, ki, nil)
		case 9: // 10% 读已提交校验，不产生新版本
			var got []byte
			var ok bool
			must(db.View(func(tx *kv.ReadTx) error {
				got, ok, _ = tx.Get(key(ki))
				return nil
			}))
			mirrorMu.Lock()
			want := mirror[ki]
			mirrorMu.Unlock()
			if want == nil && ok {
				fatalf("committed read: key %d should be absent", ki)
			}
			if want != nil && (!ok || string(got) != string(want)) {
				fatalf("committed read: key %d got %q want %q", ki, got, want)
			}
			continue // 只读操作不写日志、不推进版本
		default: // 60% 写入
			ver = beginCommit()
			reserved = true
			val := []byte(fmt.Sprintf("v%d-%d", ki, i))
			must(db.Update(func(tx *kv.WriteTx) error {
				return tx.Put(key(ki), val)
			}))
			recordChange(&changes, ki, append([]byte(nil), val...))
		}
		if reserved {
			publishCommit(ver, changes)
		}

		if i%*checkEvery == 0 {
			// 独立检查：完全不经过库代码。
			rep, err := inspect.CheckFile(*path)
			if err != nil || !rep.OK() {
				fatalf("independent check failed at op %d:\n%v", i, err)
			}
			// 顺带核对库报告的键数与镜像一致。
			mirrorMu.Lock()
			liveKeys := 0
			for _, v := range mirror {
				if v != nil {
					liveKeys++
				}
			}
			mirrorMu.Unlock()
			must(db.View(func(tx *kv.ReadTx) error {
				n, e := tx.Count()
				if e != nil {
					return e
				}
				if n != uint64(liveKeys) {
					fatalf("op %d: db count %d != mirror live keys %d", i, n, liveKeys)
				}
				return nil
			}))
			elapsed := time.Since(lastCheck)
			lastCheck = time.Now()
			fmt.Printf("op %7d  check OK  pages=%4d tree=%d free=%d pending=%d (+%v)\n",
				i, rep.TotalPages, len(rep.TreePages), len(rep.FreePages),
				len(rep.Pending), elapsed.Round(time.Millisecond))
		}
	}

	close(stop)
	wg.Wait()
	must(db.Close())

	// 关闭后再做一次独立检查，并验证重开恢复。
	rep, err := inspect.CheckFile(*path)
	must(err)
	if !rep.OK() {
		fatalf("final independent check failed: %v", rep.Errors)
	}
	db2, err := kv.Open(*path, kv.Config{ReadOnly: true})
	must(err)
	must(db2.View(func(tx *kv.ReadTx) error {
		for ki, want := range mirror {
			got, ok, _ := tx.Get(key(ki))
			if want == nil {
				if ok {
					fatalf("reopen: key %d should be absent", ki)
				}
				continue
			}
			if !ok || string(got) != string(want) {
				fatalf("reopen: key %d mismatch", ki)
			}
		}
		return nil
	}))
	must(db2.Close())

	if f := readerFailures.Load(); f != 0 {
		fatalf("%d reader consistency failures", f)
	}
	fmt.Printf("\nALL CHECKS PASSED\n")
	fmt.Printf("  operations:      %d\n", *ops)
	fmt.Printf("  concurrent reads: %d (%.0f/s)\n",
		readerReads.Load(),
		float64(readerReads.Load())/time.Since(start).Seconds())
	fmt.Printf("  final pages:      %d (tree=%d free=%d pending=%d)\n",
		rep.TotalPages, len(rep.TreePages), len(rep.FreePages), len(rep.Pending))
	fmt.Printf("  elapsed:          %v\n", time.Since(start).Round(time.Millisecond))
}

func must(err error) {
	if err != nil {
		fatalf("%v", err)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ACCEPT FAILED: "+format+"\n", args...)
	os.Exit(1)
}
