package kv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"buoykv/cmpkv"
)

// CommitInfo 记录一次提交的全部账，供网页展示和检查程序核对。
type CommitInfo struct {
	Txid         txid     `json:"txid"`
	ChangedKeys  [][]byte `json:"changed_keys"`
	NewPages     []pgid   `json:"new_pages"`
	FreedPages   []pgid   `json:"freed_pages"`
	HeightBefore int      `json:"height_before"`
	HeightAfter  int      `json:"height_after"`
	RootBefore   pgid     `json:"root_before"`
	RootAfter    pgid     `json:"root_after"`
}

// WriteTx 是串行的写事务（同一时刻全库只允许一个）。
type WriteTx struct {
	db    *DB
	cmp   cmpkv.Comparator
	root  *node
	cache map[pgid]*node // 已展开的旧页
	dirty map[*node]bool

	changed    [][]byte // 本次被 Put/Delete 的键（去重保序）
	changedSet map[string]bool

	written    map[pgid][]byte // 本次提交分配的新页内容
	newPages   []pgid          // 新页号（按分配顺序）
	freedPages []pgid          // 释放的旧页号（进 pending 组）

	heightBefore int
	nextTid      txid
}

// Update 在一个写事务里执行 fn；fn 返回 nil 才提交，否则回滚。
// 本实现所有修改都在内存节点上，回滚即丢弃——磁盘上的旧页从未被
// 覆盖，这是 copy-on-write 的天然性质。
func (db *DB) Update(fn func(tx *WriteTx) error) error {
	tx, err := db.BeginWrite()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.rollback()
		return err
	}
	return tx.Commit()
}

// BeginWrite 开启写事务。同一时刻只允许一个，否则 ErrConflict。
func (db *DB) BeginWrite() (*WriteTx, error) {
	if err := db.checkOpen(); err != nil {
		return nil, err
	}
	if db.ro {
		return nil, ErrReadOnly
	}
	db.writeMu.Lock()
	if db.writing {
		db.writeMu.Unlock()
		return nil, ErrConflict
	}
	db.writing = true

	db.metaMu.Lock()
	rootID := db.meta.root
	nextTid := db.meta.txid + 1
	db.metaMu.Unlock()

	tx := &WriteTx{
		db:         db,
		cmp:        db.cmp,
		cache:      map[pgid]*node{},
		dirty:      map[*node]bool{},
		changedSet: map[string]bool{},
		written:    map[pgid][]byte{},
		nextTid:    nextTid,
	}
	root, err := tx.loadNode(nil, rootID)
	if err != nil {
		db.writing = false
		db.writeMu.Unlock()
		return nil, err
	}
	tx.root = root
	tx.heightBefore = tx.treeHeight()
	return tx, nil
}

func (tx *WriteTx) rollback() {
	tx.db.writing = false
	tx.db.writeMu.Unlock()
}

// loadNode 把单个磁盘页展开成内存节点。分支节点只记录孩子的物理页号
// （childIDs），不递归加载子树——这是懒加载的关键，写事务只在 descend
// 走到某个孩子时才物化它，避免每次 BeginWrite 都读完整棵树。
func (tx *WriteTx) loadNode(parent *node, id pgid) (*node, error) {
	if n, ok := tx.cache[id]; ok {
		return n, nil
	}
	buf, err := tx.db.readPage(id, 0)
	if err != nil {
		return nil, err
	}
	n := &node{pgid: id, parent: parent}
	switch pageTypeOf(buf) {
	case pageLeaf:
		n.isLeaf = true
		leafScan(buf, func(k, v []byte) bool {
			n.pairs = append(n.pairs, kvPair{key: bytes.Clone(k), value: bytes.Clone(v)})
			return true
		})
		n.count = uint64(len(n.pairs))
	case pageBranch:
		n.isLeaf = false
		n.count = branchSubtreeCount(buf)
		count := int(pageCountOf(buf))
		offs := branchKeyOffsets(buf, count)
		for _, off := range offs {
			n.keys = append(n.keys, bytes.Clone(branchKeyAt(buf, off)))
		}
		// 只存物理页号，children 留等长的 nil 槽，按需填充。
		n.childIDs = make([]pgid, count)
		n.children = make([]*node, count)
		for i := 0; i < count; i++ {
			n.childIDs[i] = branchChildAt(buf, i)
		}
	default:
		return nil, fmt.Errorf("page %d: %w", id, errPageType)
	}
	tx.cache[id] = n
	return n, nil
}

// materializeChild 物化分支节点 n 的第 idx 个孩子（若尚未加载）。
func (tx *WriteTx) materializeChild(n *node, idx int) (*node, error) {
	if n.children[idx] != nil {
		return n.children[idx], nil
	}
	child, err := tx.loadNode(n, n.childIDs[idx])
	if err != nil {
		return nil, err
	}
	n.children[idx] = child
	return child, nil
}

func (tx *WriteTx) markDirty(ns ...*node) {
	for _, n := range ns {
		if !tx.dirty[n] {
			tx.dirty[n] = true
			n.dirty = true
		}
	}
}

func (tx *WriteTx) markChanged(key []byte) {
	if !tx.changedSet[string(key)] {
		tx.changedSet[string(key)] = true
		tx.changed = append(tx.changed, bytes.Clone(key))
	}
}

// Put 插入或覆盖一个键值对。
func (tx *WriteTx) Put(key, value []byte) error {
	if len(key) == 0 {
		return errors.New("buoykv: empty key")
	}
	if leafSize([]kvPair{{key: key, value: value}}) > pageSize {
		return ErrKeyTooLarge
	}
	tx.markChanged(key)
	leaf, idx := tx.descend(key)

	k := bytes.Clone(key)
	v := bytes.Clone(value)
	if idx < len(leaf.pairs) && tx.cmp.Compare(leaf.pairs[idx].key, k) == 0 {
		leaf.pairs[idx].value = v
		return nil
	}
	leaf.pairs = append(leaf.pairs, kvPair{})
	copy(leaf.pairs[idx+1:], leaf.pairs[idx:])
	leaf.pairs[idx] = kvPair{key: k, value: v}
	return nil
}

// Delete 删除一个键，键不存在时返回 false、nil。
func (tx *WriteTx) Delete(key []byte) (bool, error) {
	tx.markChanged(key)
	leaf, idx := tx.descend(key)
	if idx >= len(leaf.pairs) || tx.cmp.Compare(leaf.pairs[idx].key, key) != 0 {
		return false, nil
	}
	leaf.pairs = append(leaf.pairs[:idx], leaf.pairs[idx+1:]...)
	return true, nil
}

// Get 在写事务内读当前（含未提交修改的）值。
func (tx *WriteTx) Get(key []byte) ([]byte, bool) {
	leaf, idx := tx.descend(key)
	if idx < len(leaf.pairs) && tx.cmp.Compare(leaf.pairs[idx].key, key) == 0 {
		return bytes.Clone(leaf.pairs[idx].value), true
	}
	return nil, false
}

// descend 沿树走到应容纳 key 的叶子，返回叶子和叶子内下标。
// 经过的节点全部标脏——这就是"修改一路复制到根"的路径标记，
// spill 时只有脏节点会被重写成新页。沿途的孩子按需物化，因此一次
// 写事务只读树高那么多页，与整棵树的规模无关。
func (tx *WriteTx) descend(key []byte) (*node, int) {
	n := tx.root
	for !n.isLeaf {
		tx.markDirty(n)
		idx := n.keyIndex(tx.cmp, key)
		if idx < len(n.keys) && tx.cmp.Compare(n.keys[idx], key) == 0 {
			idx++ // 分隔键相等走右孩子，与 branchSearch 的 <= 语义一致
		}
		child, err := tx.materializeChild(n, idx)
		if err != nil {
			panic(err)
		}
		n = child
	}
	tx.markDirty(n)
	// 叶子的键在 pairs 里而不是 keys 里，必须对 pairs 二分。
	idx := sortSearchPairs(tx.cmp, n.pairs, key)
	return n, idx
}

// sortSearchPairs 返回 key 在 pairs 中的插入位置（首个 >= key 的下标）。
func sortSearchPairs(cmp cmpkv.Comparator, pairs []kvPair, key []byte) int {
	lo, hi := 0, len(pairs)
	for lo < hi {
		m := (lo + hi) / 2
		if cmp.Compare(pairs[m].key, key) < 0 {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

// treeHeight 返回当前根的树高（叶子层为 1）。直接沿物理页下行，
// 不依赖内存节点是否物化，懒加载下也正确。
func (tx *WriteTx) treeHeight() int {
	id := tx.root.pgid
	h := 0
	for {
		h++
		buf, err := tx.readBuf(id)
		if err != nil {
			return h
		}
		if pageTypeOf(buf) == pageLeaf {
			return h
		}
		id = branchChildAt(buf, 0)
	}
}

// readBuf 读物理页：优先本次写缓冲，未重写的页走磁盘。
func (tx *WriteTx) readBuf(id pgid) ([]byte, error) {
	if buf, ok := tx.written[id]; ok {
		return buf, nil
	}
	return tx.db.readPageRaw(id)
}

// minLeafPairs 是叶子再平衡的下限（约为一页的 25% 以下）。
const minLeafPairs = 4

// --- 提交 ------------------------------------------------------------------

func (tx *WriteTx) Commit() error {
	db := tx.db

	// 从再平衡到 meta 切换全程持有 metaMu。再平衡阶段的 freeOldNode
	// 会写 freelist 的 map，必须和 Snapshot 等持 metaMu 的读者互斥，
	// 否则并发检视下会触发 concurrent map writes。写事务已由 writeMu
	// 串行化，锁内不会再申请 metaMu，避免不可重入锁自死锁。
	db.metaMu.Lock()
	defer db.metaMu.Unlock()
	oldMeta := *db.meta
	tid := tx.nextTid

	// 1. 自底向上再平衡（删除造成的欠填充），重算子树计数。
	tx.rebalance(tx.root)
	tx.recount(tx.root)

	// 2. 上一版 freelist 链自身的页先登记释放。如果当前没有任何读者，
	//    全部 pending（含这些页）都可以立刻转入复用池，spill 时直接
	//    用上；有读者时它们继续钉住，绝不回收。
	if oldMeta.freelist != 0 {
		_, oldFlPages, err := db.readFreelistChain(oldMeta.freelist)
		if err != nil {
			tx.rollback()
			return err
		}
		for _, id := range oldFlPages {
			tx.freePage(tid, id)
		}
	}
	// 此处持有 metaMu，读者登记也在 metaMu 临界区内，直接读读者表
	// 即可，不需要再去抢 readerMu。
	if len(db.readers) == 0 {
		db.reclaimAllPendingLocked()
	}

	// 4. spill：脏节点整棵重写为新页，干净节点沿用旧页号。
	//    必须在构造空闲清单之前完成——spill 会释放旧树页、分配新树页，
	//    清单记录的是这一切落定后的最终空闲集合，提前固化会漏掉本次
	//    释放的页，制造孤儿页。
	newRoot, err := tx.spill(tx.root)
	if err != nil {
		tx.rollback()
		return err
	}
	if tx.root.isLeaf && len(tx.root.spillRefs) > 1 {
		promoted := &node{isLeaf: false}
		newRoot, err = tx.spillBranch(promoted, tx.root.spillRefs)
		if err != nil {
			tx.rollback()
			return err
		}
		tx.root = promoted
	}

	// 5. 空闲集合现已最终确定，再分配并编码本版清单。清单页从 freeIDs
	//    取（spill 已拿走所需树页），不会与树页抢同一页；新页号立刻进
	//    written，天然不重号。
	flHead, err := tx.buildFreelist()
	if err != nil {
		tx.rollback()
		return err
	}

	// 6. 缝合叶子 next 链，全部新页落盘并放入只读缓存。
	tx.stitchLeaves()
	for _, id := range tx.newPages {
		buf := tx.written[id]
		if err := db.pwrite(id, buf); err != nil {
			tx.rollback()
			return err
		}
		// 新 ID 的页内容此后不可变，可安全共享给所有版本读者。
		db.cachePage(id, buf)
	}
	// 本次释放（进入 pending/free）的旧页从缓存淘汰，避免缓存无限增长。
	db.evictPages(tx.freedPages)

	// 7. 第一次 fsync：数据页和清单页全部持久化之后才允许碰 meta。
	if err := db.sync(); err != nil {
		tx.rollback()
		return err
	}

	// 8. 双 meta 槽轮流切换根，再 fsync。断电时 CRC 不完整的那份
	//    meta 会被 loadExisting 拒绝，另一份始终指向自洽的旧树。
	db.meta.txid = tid
	db.meta.root = newRoot
	db.meta.freelist = flHead
	slot := pgid(tid & 1)
	if err := db.writeMeta(slot); err != nil {
		tx.rollback()
		return err
	}
	if err := db.sync(); err != nil {
		tx.rollback()
		return err
	}

	info := CommitInfo{
		Txid:         tid,
		ChangedKeys:  tx.changed,
		NewPages:     append([]pgid(nil), tx.newPages...),
		FreedPages:   append([]pgid(nil), tx.freedPages...),
		HeightBefore: tx.heightBefore,
		HeightAfter:  tx.treeHeight(),
		RootBefore:   oldMeta.root,
		RootAfter:    newRoot,
	}
	db.recordCommit(info)
	db.commits.Add(1)
	db.pagesWritten.Add(uint64(len(tx.newPages)))
	db.pagesFreed.Add(uint64(len(tx.freedPages)))

	db.writing = false
	db.writeMu.Unlock()

	// 仍持有 metaMu。读者表的写者（BeginRead/Close）都在 metaMu 临界
	// 区内改表，因此这里可以无锁读取 len 和最小 txid。
	if len(db.readers) == 0 {
		db.reclaimAllPendingLocked()
	} else {
		oldest := txidMax
		for _, r := range db.readers {
			if r.txid < oldest {
				oldest = r.txid
			}
		}
		db.reclaimPendingLocked(oldest)
	}
	return nil
}

const txidMax = ^txid(0)

func (tx *WriteTx) freePage(t txid, id pgid) {
	tx.db.fl.freePage(t, id)
	tx.freedPages = append(tx.freedPages, id)
}

// --- 再平衡 ----------------------------------------------------------------

func (tx *WriteTx) rebalance(n *node) {
	if !n.isLeaf {
		// 只递归已物化的孩子；未物化子树与磁盘一致，不可能欠填充。
		for _, c := range n.children {
			if c != nil {
				tx.rebalance(c)
			}
		}
	}
	if n.parent == nil {
		// 根坍缩：分支根只剩一个孩子时降一层。懒加载下这个唯一孩子
		// 可能还没物化，先物化它再提升。
		if !n.isLeaf && len(n.childIDs) == 1 {
			only, err := tx.materializeChild(n, 0)
			if err != nil {
				panic(err)
			}
			only.parent = nil
			tx.root = only
			tx.markDirty(only)
			tx.freeOldNode(n)
		}
		return
	}
	underfull := n.isLeaf && len(n.pairs) < minLeafPairs
	if !n.isLeaf && len(n.childIDs) < 2 {
		underfull = true
	}
	if !underfull {
		return
	}
	tx.mergeOrRedistribute(n)
}

func (tx *WriteTx) mergeOrRedistribute(n *node) {
	p := n.parent
	idx := childIndex(p, n)
	// 再平衡要读写左右邻居，先把它们物化（懒加载下可能还是 nil）。
	var left, right *node
	if idx > 0 {
		c, err := tx.materializeChild(p, idx-1)
		if err != nil {
			panic(err)
		}
		left = c
	}
	if idx+1 < len(p.children) {
		c, err := tx.materializeChild(p, idx+1)
		if err != nil {
			panic(err)
		}
		right = c
	}

	if n.isLeaf {
		if left != nil && leafSize(append(append([]kvPair{}, left.pairs...), n.pairs...)) <= pageSize {
			left.pairs = append(left.pairs, n.pairs...)
			tx.removeChild(p, idx)
			tx.freeOldNode(n)
			tx.markDirty(left, p)
			return
		}
		if right != nil && leafSize(append(append([]kvPair{}, n.pairs...), right.pairs...)) <= pageSize {
			n.pairs = append(n.pairs, right.pairs...)
			tx.removeChild(p, idx+1)
			tx.freeOldNode(right)
			tx.markDirty(n, p)
			return
		}
		if left != nil && len(left.pairs) > minLeafPairs {
			n.pairs = append([]kvPair{left.pairs[len(left.pairs)-1]}, n.pairs...)
			left.pairs = left.pairs[:len(left.pairs)-1]
			p.keys[idx-1] = bytes.Clone(n.pairs[0].key)
			tx.markDirty(left, n, p)
			return
		}
		if right != nil && len(right.pairs) > minLeafPairs {
			n.pairs = append(n.pairs, right.pairs[0])
			right.pairs = right.pairs[1:]
			p.keys[idx] = bytes.Clone(right.pairs[0].key)
			tx.markDirty(right, n, p)
			return
		}
	}

	// 单孩子的中间分支节点：把它的内容并入父节点。
	if !n.isLeaf && len(n.childIDs) == 1 {
		// 合并要碰唯一孩子，先物化。
		if n.children[0] == nil {
			if _, err := tx.materializeChild(n, 0); err != nil {
				panic(err)
			}
		}
		tx.collapseBranch(p, n, idx)
	}
}

func (tx *WriteTx) collapseBranch(p, n *node, idx int) {
	kids := append([]*node{}, n.children...)
	nkeys := append([][]byte{}, n.keys...)
	p.children = append(p.children[:idx], append(kids, p.children[idx+1:]...)...)
	// childIDs 同步维护：用 n 的孩子页号替换被删的槽。
	p.childIDs = append(p.childIDs[:idx], append(append([]pgid{}, n.childIDs...), p.childIDs[idx+1:]...)...)
	rightKeys := append([][]byte{}, p.keys[idx+1:]...)
	p.keys = append(append(append([][]byte{}, p.keys[:idx]...), nkeys...), rightKeys...)
	for _, c := range kids {
		c.parent = p
	}
	tx.freeOldNode(n)
	tx.markDirty(p)
}

// removeChild 从父节点删掉孩子 idx，同时删掉对应的分隔键。children 和
// childIDs 两个切片都要同步删除，保持等长。
func (tx *WriteTx) removeChild(p *node, idx int) {
	p.children = append(p.children[:idx], p.children[idx+1:]...)
	p.childIDs = append(p.childIDs[:idx], p.childIDs[idx+1:]...)
	if idx == 0 {
		p.keys = p.keys[1:]
	} else {
		p.keys = append(p.keys[:idx-1], p.keys[idx:]...)
	}
	tx.markDirty(p)
}

func childIndex(p, n *node) int {
	for i, c := range p.children {
		if c == n {
			return i
		}
	}
	return -1
}

// freeOldNode 把节点的旧物理页挂进本次提交的 pending 组。
func (tx *WriteTx) freeOldNode(n *node) {
	if n.pgid != 0 {
		tx.freePage(tx.nextTid, n.pgid)
		n.pgid = 0
	}
}

// recount 自底向上重算子树计数。未物化的子树与磁盘一致，直接用磁盘
// 上持久化的子树计数，不递归展开。
func (tx *WriteTx) recount(n *node) uint64 {
	if n.isLeaf {
		n.count = uint64(len(n.pairs))
		return n.count
	}
	var total uint64
	for i, c := range n.children {
		if c == nil {
			total += tx.diskSubtreeCount(n.childIDs[i])
			continue
		}
		total += tx.recount(c)
	}
	n.count = total
	return total
}

// --- spill：脏路径整棵复制 -------------------------------------------------

// childRef 是物化后的一个物理孩子：它的子树最小键（minKey 为 nil
// 表示序列首个孩子，不需要分隔键）和物理页号。
type childRef struct {
	minKey []byte
	id     pgid
	count  uint64
}

// spill 后序遍历：先物化孩子，再用孩子的物理页序列重建本节点。
// 干净节点直接沿用旧页号；脏节点分配新页，旧页入 pending。
//
// 无论叶子脏不脏，都要保证它的 spillRefs 非空：父分支靠这个序列
// 物化孩子引用。干净叶子只有一页，spillRefs 填一个指向旧页的 ref。
func (tx *WriteTx) spill(n *node) (pgid, error) {
	if n.isLeaf {
		if !tx.dirty[n] {
			if len(n.spillRefs) == 0 {
				n.spillRefs = []childRef{{
					minKey: nil, // 是否需要分隔键由它在父序列中的位置决定
					id:     n.pgid,
					count:  n.count,
				}}
			}
			return n.pgid, nil
		}
		return tx.spillLeaf(n)
	}
	// 分支节点。未物化的孩子（children[i]==nil）与磁盘完全一致，直接
	// 用它的物理页号和磁盘上的子树计数，不递归；物化了的孩子才 spill。
	var refs []childRef
	for i, c := range n.children {
		if c == nil {
			id := n.childIDs[i]
			refs = append(refs, childRef{minKey: nil, id: id, count: tx.diskSubtreeCount(id)})
			continue
		}
		if _, err := tx.spill(c); err != nil {
			return 0, err
		}
		if c.isLeaf {
			refs = append(refs, c.spillRefs...)
		} else {
			refs = append(refs, childRef{minKey: nil, id: c.pgid, count: c.count})
		}
	}
	// 规整 minKey：分支页只对第一个孩子省略分隔键，其余孩子的
	// minKey 必须是它子树的真实最小键，否则查找会走错孩子导致丢键。
	// 未物化孩子和干净叶子产生的占位 ref 这里从磁盘补真实最小键。
	for i := range refs {
		if i == 0 {
			refs[i].minKey = nil
			continue
		}
		if refs[i].minKey == nil {
			refs[i].minKey = tx.physicalMinKey(refs[i].id)
		}
	}
	if !tx.dirty[n] {
		// 本页没脏，沿用旧页号；其未物化孩子本就与磁盘一致。
		return n.pgid, nil
	}
	return tx.spillBranch(n, refs)
}

// diskSubtreeCount 读物理页 id 的子树键计数（不经过内存节点）。
func (tx *WriteTx) diskSubtreeCount(id pgid) uint64 {
	buf, ok := tx.written[id]
	if !ok {
		var err error
		buf, err = tx.db.readPageRaw(id)
		if err != nil {
			panic(err)
		}
	}
	if pageTypeOf(buf) == pageLeaf {
		return uint64(pageCountOf(buf))
	}
	return branchSubtreeCount(buf)
}

// physicalMinKey 返回物理页 id 子树的最小键。优先从本次写缓冲读，
// 旧页（未重写）则从磁盘读。
func (tx *WriteTx) physicalMinKey(id pgid) []byte {
	buf, err := tx.readBuf(id)
	if err != nil {
		return nil
	}
	switch pageTypeOf(buf) {
	case pageLeaf:
		return bytes.Clone(leafFirstKey(buf))
	case pageBranch:
		return tx.physicalMinKey(branchChildAt(buf, 0))
	default:
		return nil
	}
}

// spillLeaf 把叶子的键值对按页容量切成多个新叶子页。用增量字节计数
// 判断是否换页，避免对累计切片反复 append 复制（那会退化成 O(m²)）。
func (tx *WriteTx) spillLeaf(n *node) (pgid, error) {
	if n.pgid != 0 {
		tx.freeOldNode(n)
	}
	var chunks [][]kvPair
	cur := []kvPair{}
	curSize := 0 // 当前 chunk 已用的页内字节（含叶子 next 前缀）
	for _, p := range n.pairs {
		ps := pairEncodedSize(p)
		if len(cur) > 0 && pageHeaderSize+leafBodyPrefix+curSize+ps > pageSize {
			chunks = append(chunks, cur)
			cur = []kvPair{}
			curSize = 0
		}
		cur = append(cur, p)
		curSize += ps
	}
	chunks = append(chunks, cur) // 空叶子也保留一页

	n.spillRefs = n.spillRefs[:0]
	for i, ch := range chunks {
		id, err := tx.allocAndWrite(func(buf []byte) {
			encodeLeaf(buf, 0, ch) // next 先填 0，stitchLeaves 统一缝合
		})
		if err != nil {
			return 0, err
		}
		var minKey []byte
		if i > 0 {
			minKey = bytes.Clone(ch[0].key)
		}
		n.spillRefs = append(n.spillRefs, childRef{
			minKey: minKey,
			id:     id,
			count:  uint64(len(ch)),
		})
	}
	n.pgid = n.spillRefs[0].id
	return n.pgid, nil
}

// pairEncodedSize 返回单个键值对在叶子页体里占用的字节（长度前缀+数据）。
func pairEncodedSize(p kvPair) int {
	return uvarintLen(uint64(len(p.key))) + len(p.key) +
		uvarintLen(uint64(len(p.value))) + len(p.value)
}

// spillBranch 用孩子物理页序列自底向上构造分支页，单层装不下就
// 继续向上叠层，直到收成一个根页。
func (tx *WriteTx) spillBranch(n *node, refs []childRef) (pgid, error) {
	if n.pgid != 0 {
		tx.freeOldNode(n)
	}
	level := refs
	var rootID pgid
	for {
		// 每层都规整 minKey：序列第一个孩子省略分隔键，其余必须有
		// 真实最小键。上层 flush 产生的占位 ref 在这里补齐。
		for i := range level {
			if i == 0 {
				level[i].minKey = nil
			} else if level[i].minKey == nil {
				level[i].minKey = tx.physicalMinKey(level[i].id)
			}
		}
		var next []childRef
		var kids []pgid
		var keys [][]byte
		var count uint64
		firstMin := level[0].minKey
		flush := func() error {
			if len(kids) == 0 {
				return nil
			}
			id, err := tx.allocAndWrite(func(buf []byte) {
				encodeBranch(buf, count, kids, keys)
			})
			if err != nil {
				return err
			}
			next = append(next, childRef{minKey: firstMin, id: id, count: count})
			kids, keys, count, firstMin = nil, nil, 0, nil
			return nil
		}
		for i, e := range level {
			if len(kids) > 0 && branchSize(len(kids)+1, append(append([][]byte{}, keys...), e.minKey)) > pageSize {
				if err := flush(); err != nil {
					return 0, err
				}
			}
			if len(kids) == 0 {
				firstMin = e.minKey
			}
			kids = append(kids, e.id)
			if i > 0 {
				keys = append(keys, bytes.Clone(e.minKey))
			}
			count += e.count
		}
		if err := flush(); err != nil {
			return 0, err
		}
		if len(next) == 1 {
			rootID = next[0].id
			break
		}
		level = next
	}
	n.pgid = rootID
	n.count = sumRefCount(refs)
	return rootID, nil
}

func sumRefCount(refs []childRef) uint64 {
	var s uint64
	for _, r := range refs {
		s += r.count
	}
	return s
}

// allocAndWrite 分配一个物理页（优先复用空闲页）并暂存内容。
// 调用方必须已经持有 db.metaMu（Commit 全程持锁）。
func (tx *WriteTx) allocAndWrite(fill func(buf []byte)) (pgid, error) {
	id := tx.db.allocLocked()

	buf := make([]byte, pageSize)
	if fill != nil {
		fill(buf)
	}
	if _, exists := tx.written[id]; exists {
		// 同一个物理页在一次提交里被分配两次，必然是记账 bug——
		// 继续下去会让两个逻辑页互相覆盖。
		panic(fmt.Sprintf("buoykv: page %d allocated twice in one commit", id))
	}
	tx.written[id] = buf
	tx.newPages = append(tx.newPages, id)
	return id, nil
}

// stitchLeaves 按叶子在树中的逻辑顺序缝合 next 指针。此时所有页都已
// 物化（在 written 或磁盘上），直接沿物理树收集叶子即可，与内存节点
// 是否懒加载无关。
func (tx *WriteTx) stitchLeaves() {
	order := tx.physicalLeafOrder(tx.root.pgid)
	for i := 0; i+1 < len(order); i++ {
		buf := tx.written[order[i]]
		if buf == nil {
			continue // 未重写的旧页 next 链保持不动
		}
		binary.LittleEndian.PutUint64(buf[pageHeaderSize:], uint64(order[i+1]))
		sealPage(buf)
	}
}

// physicalLeafOrder 从一个分支/叶子物理页出发，按页内孩子顺序返回
// 全部叶子页号。
func (tx *WriteTx) physicalLeafOrder(id pgid) []pgid {
	buf, err := tx.readBuf(id)
	if err != nil {
		return []pgid{id}
	}
	if pageTypeOf(buf) == pageLeaf {
		return []pgid{id}
	}
	var out []pgid
	count := int(pageCountOf(buf))
	for i := 0; i < count; i++ {
		out = append(out, tx.physicalLeafOrder(branchChildAt(buf, i))...)
	}
	return out
}

// buildFreelist 在树全部物化、空闲集合最终确定之后，把当前 freelist
// 分页分配并编码，返回链头页号。先一次性分配所有清单页（页号进入
// written，与树页不重号），再回填 next 指针并编码。
func (tx *WriteTx) buildFreelist() (pgid, error) {
	chunks := tx.db.fl.chunk()
	ids := make([]pgid, len(chunks))
	for i := range chunks {
		id, err := tx.allocAndWrite(nil)
		if err != nil {
			return 0, err
		}
		ids[i] = id
	}
	for i, toks := range chunks {
		next := pgid(0)
		if i+1 < len(ids) {
			next = ids[i+1]
		}
		pageToks := append([]freelistToken(nil), toks...)
		pageToks[0] = freelistToken{flTagNext, uint64(next)}
		encodeFreelist(tx.written[ids[i]], pageToks)
	}
	return ids[0], nil
}
