package kv

// reclaimPendingLocked 要求调用方已经持有 metaMu。
//
// 版本语义：事务 t 提交时释放的页属于 t-1 版及更早的树。打开于版本
// r 的读快照持有的是 r 版树，所以只要存在 r >= t 的读者，该页就仍
// 可能被遍历，必须继续钉住。oldest 是当前最老读者的版本；组 t 可回收
// 当且仅当 oldest < t（连最老的读者看到的版本都比 t 旧）。
func (db *DB) reclaimPendingLocked(oldest txid) {
	var ready []txid
	for t := range db.fl.pending {
		// 读者 r 引用组 t 的页当且仅当 r < t；最老读者都 >= t 才安全。
		if oldest >= t {
			ready = append(ready, t)
		}
	}
	for _, t := range ready {
		db.fl.release(t)
	}
}

// reclaimAllPendingLocked 在确认当前没有任何读者时，把全部 pending
// 组一次性转入可复用池。仅允许在写事务持 metaMu 且读者表为空时调用
// （提交开头回收旧 freelist 页的快速路径）。
func (db *DB) reclaimAllPendingLocked() {
	for t := range db.fl.pending {
		db.fl.release(t)
	}
}

func (db *DB) recordCommit(info CommitInfo) {
	db.histMu.Lock()
	db.history = append(db.history, info)
	if len(db.history) > historyCap {
		db.history = db.history[len(db.history)-historyCap:]
	}
	db.histMu.Unlock()
}

// History 返回提交历史的副本（最新的在最后）。
func (db *DB) History() []CommitInfo {
	db.histMu.Lock()
	defer db.histMu.Unlock()
	out := make([]CommitInfo, len(db.history))
	copy(out, db.history)
	return out
}

// PageClass 是网页上一页的分类。
type PageClass string

const (
	PageMeta        PageClass = "meta"      // 两个 meta 槽
	PageReachable   PageClass = "reachable" // 当前根可达的树页
	PageFreelist    PageClass = "freelist"  // 空闲清单自身占用的页
	PageFree        PageClass = "free"      // 空闲可复用
	PagePending     PageClass = "pending"   // 旧版本页，等读者离开
	PageUnreachable PageClass = "orphan"    // 以上都不是（异常，检查程序会报错）
)

// PageInfo 是单页的运行时状态。
type PageInfo struct {
	ID         pgid      `json:"id"`
	Class      PageClass `json:"class"`
	Type       uint16    `json:"type"`
	PendingTx  txid      `json:"pending_tx,omitempty"`
	InPrevRoot bool      `json:"in_prev_root"`
}

// ReaderInfo 是网页上一个读者的信息。
type ReaderInfo struct {
	ID   uint64 `json:"id"`
	TxID txid   `json:"txid"`
	Root pgid   `json:"root"`
}

// Stats 是 /api/state 的完整快照。
type Stats struct {
	CurrentTxid  txid         `json:"current_txid"`
	CurrentRoot  pgid         `json:"current_root"`
	PrevRoot     pgid         `json:"prev_root"`
	PrevTxid     txid         `json:"prev_txid"`
	TotalPages   uint64       `json:"total_pages"`
	FreelistHead pgid         `json:"freelist_head"`
	Comparator   string       `json:"comparator"`
	TreeHeight   int          `json:"tree_height"`
	KeyCount     uint64       `json:"key_count"`
	Pages        []PageInfo   `json:"pages"`
	Readers      []ReaderInfo `json:"readers"`
	Commits      uint64       `json:"commits"`
	PagesWritten uint64       `json:"pages_written"`
	PagesFreed   uint64       `json:"pages_freed"`
	FreeCount    int          `json:"free_count"`
	PendingCount int          `json:"pending_count"`
}

// Snapshot 汇总网页需要的全部运行时状态。读 meta 和 freelist 时持
// metaMu，遍历树用一次性读路径（不登记读者，不回收任何页）。
func (db *DB) Snapshot() (*Stats, error) {
	if err := db.checkOpen(); err != nil {
		return nil, ErrClosed
	}
	db.metaMu.Lock()
	m := *db.meta
	free, pending := db.fl.snapshot()
	db.metaMu.Unlock()

	db.histMu.Lock()
	var prevRoot pgid
	var prevTxid txid
	if n := len(db.history); n >= 1 {
		prevRoot = db.history[n-1].RootBefore
		prevTxid = db.history[n-1].Txid - 1
		if n >= 2 {
			prevTxid = db.history[n-2].Txid
		}
	}
	db.histMu.Unlock()

	reachable, pageTypes, height, keyCount, err := db.classifyTree(m.root)
	if err != nil {
		return nil, err
	}
	prevReach := map[pgid]bool{}
	if prevRoot != 0 {
		prevReach, _, _, _, err = db.classifyTree(prevRoot)
		if err != nil {
			return nil, err
		}
	}

	flIDs := map[pgid]bool{}
	if m.freelist != 0 {
		_, ids, err := db.readFreelistChain(m.freelist)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			flIDs[id] = true
		}
	}
	freeSet := map[pgid]bool{}
	for _, id := range free {
		freeSet[id] = true
	}
	pendingSet := map[pgid]txid{}
	for t, ids := range pending {
		for _, id := range ids {
			pendingSet[id] = t
		}
	}

	pages := make([]PageInfo, 0, m.totalPages)
	for id := pgid(0); id < pgid(m.totalPages); id++ {
		pi := PageInfo{ID: id, Type: pageTypes[id], InPrevRoot: prevReach[id]}
		switch {
		case id < 2:
			pi.Class = PageMeta
		case reachable[id]:
			pi.Class = PageReachable
		case flIDs[id]:
			pi.Class = PageFreelist
		case freeSet[id]:
			pi.Class = PageFree
		case pendingSet[id] != 0:
			pi.Class = PagePending
			pi.PendingTx = pendingSet[id]
		default:
			pi.Class = PageUnreachable
		}
		pages = append(pages, pi)
	}

	db.readerMu.Lock()
	readers := make([]ReaderInfo, 0, len(db.readers))
	for _, r := range db.readers {
		readers = append(readers, ReaderInfo{ID: r.id, TxID: r.txid, Root: r.root})
	}
	db.readerMu.Unlock()

	return &Stats{
		CurrentTxid:  m.txid,
		CurrentRoot:  m.root,
		PrevRoot:     prevRoot,
		PrevTxid:     prevTxid,
		TotalPages:   m.totalPages,
		FreelistHead: m.freelist,
		Comparator:   m.cmpName,
		TreeHeight:   height,
		KeyCount:     keyCount,
		Pages:        pages,
		Readers:      readers,
		Commits:      db.commits.Load(),
		PagesWritten: db.pagesWritten.Load(),
		PagesFreed:   db.pagesFreed.Load(),
		FreeCount:    len(freeSet),
		PendingCount: len(pendingSet),
	}, nil
}

// classifyTree 从给定根 BFS 遍历，返回可达页集合、页类型表、树高和键数。
func (db *DB) classifyTree(root pgid) (map[pgid]bool, map[pgid]uint16, int, uint64, error) {
	reach := map[pgid]bool{}
	types := map[pgid]uint16{}
	height := 0
	var keyCount uint64

	type frame struct {
		id    pgid
		depth int
	}
	queue := []frame{{root, 1}}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if reach[f.id] {
			continue
		}
		reach[f.id] = true
		buf, err := db.readPageRaw(f.id)
		if err != nil {
			return nil, nil, 0, 0, err
		}
		typ := pageTypeOf(buf)
		types[f.id] = typ
		if f.depth > height {
			height = f.depth
		}
		switch typ {
		case pageLeaf:
			keyCount += uint64(pageCountOf(buf))
		case pageBranch:
			count := int(pageCountOf(buf))
			for i := 0; i < count; i++ {
				queue = append(queue, frame{branchChildAt(buf, i), f.depth + 1})
			}
		default:
			return nil, nil, 0, 0, errPageType
		}
	}
	return reach, types, height, keyCount, nil
}
