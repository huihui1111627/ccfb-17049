package kv

import (
	"bytes"
	"sync"

	"buoykv/cmpkv"
)

// ReadTx 是一个一致性只读快照：打开时记录根页号和事务号，之后无论
// 写事务怎么提交，遍历的都是这一版的树。
//
// ReadTx 供单个 goroutine 使用，不是并发安全的；需要并发读时每个
// goroutine 各开一个。各读者之间除读者登记表外没有共享可变状态，
// 因此读吞吐随读者数线性增长。
type ReadTx struct {
	db     *DB
	id     uint64
	root   pgid
	txid   txid
	cmp    cmpkv.Comparator
	mu     sync.Mutex
	closed bool
}

// View 在一个读快照里执行 fn。fn 返回的 error 会原样透传。
func (db *DB) View(fn func(tx *ReadTx) error) error {
	tx, err := db.BeginRead()
	if err != nil {
		return err
	}
	defer tx.Close()
	return fn(tx)
}

// BeginRead 打开一个读快照。用完必须 Close，否则旧版本页永远无法复用。
func (db *DB) BeginRead() (*ReadTx, error) {
	if err := db.checkOpen(); err != nil {
		return nil, err
	}
	// 在同一个 metaMu 临界区里取快照根并登记读者：写事务提交也持
	// metaMu，因此它判断"有无读者"时看到的读者表和快照版本严格一致，
	// 不会出现读者已拿到旧根、写事务却以为没读者而回收旧页的窗口。
	db.metaMu.Lock()
	root := db.meta.root
	tid := db.meta.txid

	db.readerMu.Lock()
	id := db.nextRID
	db.nextRID++
	tx := &ReadTx{db: db, id: id, root: root, txid: tid, cmp: db.cmp}
	db.readers[id] = tx
	db.readerMu.Unlock()

	db.metaMu.Unlock()
	return tx, nil
}

// Root 返回快照根页号。
func (tx *ReadTx) Root() pgid { return tx.root }

// TxID 返回快照对应的版本号。
func (tx *ReadTx) TxID() txid { return tx.txid }

// Close 归还快照。关闭后再调用方法会返回 ErrClosed。
func (tx *ReadTx) Close() error {
	tx.mu.Lock()
	if tx.closed {
		tx.mu.Unlock()
		return ErrClosed
	}
	tx.closed = true
	tx.mu.Unlock()

	// 锁顺序与 BeginRead 保持一致：先 metaMu 再 readerMu，避免和
	// 写事务提交（持 metaMu 读读者表）形成锁环。
	db := tx.db
	db.metaMu.Lock()
	db.readerMu.Lock()
	delete(db.readers, tx.id)
	readerN := len(db.readers)
	oldest := txidMax
	for _, r := range db.readers {
		if r.txid < oldest {
			oldest = r.txid
		}
	}
	db.readerMu.Unlock()

	if readerN == 0 {
		db.reclaimAllPendingLocked()
	} else {
		db.reclaimPendingLocked(oldest)
	}
	db.metaMu.Unlock()
	return nil
}

func (tx *ReadTx) check() error {
	if tx.closed {
		return ErrClosed
	}
	return tx.db.checkOpen()
}

// Get 返回键对应的值；不存在时 value 为 nil、ok 为 false。
func (tx *ReadTx) Get(key []byte) (value []byte, ok bool, err error) {
	if err := tx.check(); err != nil {
		return nil, false, err
	}
	buf, err := tx.db.readPage(tx.root, 0)
	if err != nil {
		return nil, false, err
	}
	for {
		switch pageTypeOf(buf) {
		case pageBranch:
			idx := branchSearch(tx.cmp, buf, key)
			buf, err = tx.db.readPage(branchChildAt(buf, idx), 0)
			if err != nil {
				return nil, false, err
			}
		case pageLeaf:
			var out []byte
			found := false
			leafScan(buf, func(k, v []byte) bool {
				if tx.cmp.Compare(k, key) == 0 {
					out = v
					found = true
					return false
				}
				return true // 叶子内条目有序但可能不是首条，扫完整个页
			})
			if !found {
				return nil, false, nil
			}
			return bytes.Clone(out), true, nil
		default:
			return nil, false, errPageType
		}
	}
}

// branchSearch 在分支页里找 key 应走的孩子下标：返回第一个分隔键
// 大于 key 的位置；key 大于等于所有分隔键时返回最后一个孩子。
func branchSearch(cmp cmpkv.Comparator, buf []byte, key []byte) int {
	count := int(pageCountOf(buf))
	offs := branchKeyOffsets(buf, count)
	lo, hi := 0, len(offs)
	for lo < hi {
		mid := (lo + hi) / 2
		k := branchKeyAt(buf, offs[mid])
		if cmp.Compare(k, key) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// Each 按比较器顺序遍历全部键值对。fn 返回 false 可提前停止。
func (tx *ReadTx) Each(fn func(key, value []byte) bool) error {
	if err := tx.check(); err != nil {
		return err
	}
	id, err := tx.leftmostLeaf(tx.root)
	if err != nil {
		return err
	}
	for id != 0 {
		buf, err := tx.db.readPage(id, pageLeaf)
		if err != nil {
			return err
		}
		cont := true
		leafScan(buf, func(k, v []byte) bool {
			cont = fn(bytes.Clone(k), bytes.Clone(v))
			return cont
		})
		if !cont {
			return nil
		}
		id = leafNext(buf)
	}
	return nil
}

// ScanPrefix 遍历以 prefix 开头的键。
func (tx *ReadTx) ScanPrefix(prefix []byte, fn func(key, value []byte) bool) error {
	if err := tx.check(); err != nil {
		return err
	}
	id, err := tx.descendLeaf(prefix)
	if err != nil {
		return err
	}
	for id != 0 {
		buf, err := tx.db.readPage(id, pageLeaf)
		if err != nil {
			return err
		}
		stop := false
		leafScan(buf, func(k, v []byte) bool {
			if bytes.HasPrefix(k, prefix) {
				if !fn(bytes.Clone(k), bytes.Clone(v)) {
					stop = true
					return false // 调用方要求提前停止
				}
				return true
			}
			// 不匹配前缀。叶子内键有序：只有当键已经严格越过前缀区间，
			// 后面的键才都不可能再匹配，此时才停止；否则（键仍小于前缀，
			// 常见于定位到的叶子起点早于前缀）必须继续扫本叶后续的键，
			// 绝不能在这里返回 false，那会中止整个叶子的扫描。
			if tx.cmp.Compare(k, prefix) > 0 {
				stop = true
				return false
			}
			return true
		})
		if stop {
			return nil
		}
		id = leafNext(buf)
	}
	return nil
}

// descendLeaf 从根下行到（按比较器）应包含 key 的叶子页号。
func (tx *ReadTx) descendLeaf(key []byte) (pgid, error) {
	id := tx.root
	for {
		buf, err := tx.db.readPage(id, 0)
		if err != nil {
			return 0, err
		}
		if pageTypeOf(buf) == pageLeaf {
			return id, nil
		}
		idx := branchSearch(tx.cmp, buf, key)
		id = branchChildAt(buf, idx)
	}
}

func (tx *ReadTx) leftmostLeaf(root pgid) (pgid, error) {
	id := root
	for {
		buf, err := tx.db.readPage(id, 0)
		if err != nil {
			return 0, err
		}
		if pageTypeOf(buf) == pageLeaf {
			return id, nil
		}
		id = branchChildAt(buf, 0)
	}
}

// Count 返回全树键总数（根节点记录的子树计数，O(1)）。
func (tx *ReadTx) Count() (uint64, error) {
	if err := tx.check(); err != nil {
		return 0, err
	}
	return tx.subtreeCount(tx.root), nil
}

// PrefixCount 返回以 prefix 开头的键数，复杂度 O(树高)，不遍历键。
// 思路：rank(prefix 上界) - rank(prefix 下界)，rank 通过沿树累加
// 左侧兄弟子树的 count 得到，每层 O(1) 次页读取外加一次分支解析。
func (tx *ReadTx) PrefixCount(prefix []byte) (uint64, error) {
	if err := tx.check(); err != nil {
		return 0, err
	}
	lo, err := tx.rank(prefix)
	if err != nil {
		return 0, err
	}
	ub := prefixUpperBound(prefix)
	if ub == nil {
		total, err := tx.Count()
		if err != nil {
			return 0, err
		}
		return total - lo, nil
	}
	hi, err := tx.rank(ub)
	if err != nil {
		return 0, err
	}
	return hi - lo, nil
}

// rank 返回严格小于 key 的键的数量。
func (tx *ReadTx) rank(key []byte) (uint64, error) {
	var rank uint64
	id := tx.root
	for {
		buf, err := tx.db.readPage(id, 0)
		if err != nil {
			return 0, err
		}
		if pageTypeOf(buf) == pageLeaf {
			leafScan(buf, func(k, _ []byte) bool {
				if tx.cmp.Compare(k, key) < 0 {
					rank++
					return true
				}
				return false
			})
			return rank, nil
		}
		count := int(pageCountOf(buf))
		idx := branchSearch(tx.cmp, buf, key) // 第一个分隔键 > key
		// 孩子 0..idx-1 全部落在 key 左侧，整棵子树计数累加。
		for c := 0; c < idx; c++ {
			rank += tx.subtreeCount(branchChildAt(buf, c))
		}
		_ = count
		id = branchChildAt(buf, idx)
	}
}

func (tx *ReadTx) subtreeCount(id pgid) uint64 {
	buf, err := tx.db.readPage(id, 0)
	if err != nil {
		return 0
	}
	if pageTypeOf(buf) == pageLeaf {
		return uint64(pageCountOf(buf))
	}
	return branchSubtreeCount(buf)
}

// Locate 返回 key 所在叶子页号，以及从根到叶子经过的全部页号。
// key 不存在时 ok 为 false，但路径仍然返回（指向它本该在的叶子）。
func (tx *ReadTx) Locate(key []byte) (leaf pgid, path []pgid, ok bool, err error) {
	if e := tx.check(); e != nil {
		return 0, nil, false, e
	}
	id := tx.root
	for {
		path = append(path, id)
		buf, e := tx.db.readPage(id, 0)
		if e != nil {
			return 0, nil, false, e
		}
		switch pageTypeOf(buf) {
		case pageBranch:
			idx := branchSearch(tx.cmp, buf, key)
			id = branchChildAt(buf, idx)
		case pageLeaf:
			found := false
			leafScan(buf, func(k, _ []byte) bool {
				if tx.cmp.Compare(k, key) == 0 {
					found = true
					return false
				}
				return true
			})
			return id, path, found, nil
		default:
			return 0, nil, false, errPageType
		}
	}
}

// prefixUpperBound 返回字典序上 prefix 的最小"非前缀"键：把前缀
// 末尾非 0xFF 字节 +1 并截掉后缀；全 0xFF 时返回 nil 表示无上界。
func prefixUpperBound(prefix []byte) []byte {
	ub := append([]byte(nil), prefix...)
	for i := len(ub) - 1; i >= 0; i-- {
		if ub[i] != 0xFF {
			ub[i]++
			return ub[:i+1]
		}
	}
	return nil
}
