package kv

import "sort"

// freelist 管理两类物理页：
//
//	freeIDs 已确认没有任何读者引用、可以立刻复用的页
//	pending 某次提交释放、但仍可能被旧读者遍历的页；等最老读者离开
//	        对应版本后才转入 freeIDs
//
// cache 是两者的并集，用来防止同一页被重复释放。pendingSet 是
// pending 的页号视图，allocate 时必须跳过——即使某页同时出现在
// freeIDs 里（理论上不该发生，这里是硬保护），只要还有读者钉着
// 就绝不能分出去。
type freelist struct {
	freeIDs    []pgid
	pending    map[txid][]pgid
	cache      map[pgid]bool
	pendingSet map[pgid]bool
	pages      []pgid
}

func newFreelist() *freelist {
	return &freelist{
		pending:    map[txid][]pgid{},
		cache:      map[pgid]bool{},
		pendingSet: map[pgid]bool{},
	}
}

// freePage 把页号登记到事务 t 的待释放组。重复释放直接忽略。
func (f *freelist) freePage(t txid, id pgid) {
	if id < 2 || f.cache[id] { // 0/1 永远是 meta 页
		return
	}
	f.cache[id] = true
	f.pendingSet[id] = true
	f.pending[t] = append(f.pending[t], id)
}

// release 把事务 t 的待释放页转入可复用池。仅在确认没有读者还停留在
// t 之前的版本时调用。
func (f *freelist) release(t txid) {
	ids, ok := f.pending[t]
	if !ok {
		return
	}
	delete(f.pending, t)
	for _, id := range ids {
		delete(f.pendingSet, id)
		f.freeIDs = append(f.freeIDs, id)
	}
	sort.Slice(f.freeIDs, func(i, j int) bool { return f.freeIDs[i] < f.freeIDs[j] })
	f.freeIDs = dedupPgids(f.freeIDs)
}

// allocate 取一个可复用页号；池里没有安全页时返回 0，由调用方扩文件。
// 关键约束：pendingSet 里的页（被旧读者钉住）永远不会被返回。
func (f *freelist) allocate() pgid {
	for len(f.freeIDs) > 0 {
		id := f.freeIDs[len(f.freeIDs)-1]
		f.freeIDs = f.freeIDs[:len(f.freeIDs)-1]
		if f.pendingSet[id] {
			continue // 仍被读者钉住，留在 cache 里，跳过
		}
		delete(f.cache, id)
		return id
	}
	return 0
}

// freeCount / pendingCount 供网页展示。
func (f *freelist) freeCount() int {
	n := 0
	for _, id := range f.freeIDs {
		if !f.pendingSet[id] {
			n++
		}
	}
	return n
}

func (f *freelist) pendingCount() int { return len(f.pendingSet) }

func (f *freelist) snapshot() (free []pgid, pending map[txid][]pgid) {
	free = append([]pgid(nil), f.freeIDs...)
	pending = make(map[txid][]pgid, len(f.pending))
	for t, ids := range f.pending {
		pending[t] = append([]pgid(nil), ids...)
	}
	return free, pending
}

// load 从磁盘清单链重建状态。重新打开库时不存在任何读者，所有
// pending 组（无论标签如何）都立刻归入可复用池——这是安全的，因为
// pending 页在新根里不可达，而重启后没有快照能指向旧根。
//
// 解析按一条跨页 token 流进行：先去掉每页的 next 头再拍平，pending
// 组因此可以自然地跨越页边界。
func (f *freelist) load(tokens [][]freelistToken) {
	f.freeIDs = nil
	f.pending = map[txid][]pgid{}
	f.cache = map[pgid]bool{}
	f.pendingSet = map[pgid]bool{}
	f.pages = nil

	var stream []freelistToken
	for _, page := range tokens {
		if len(page) == 0 || page[0].tag != flTagNext {
			panic(errBadPage)
		}
		stream = append(stream, page[1:]...) // 跳过每页的 next 头
	}

	var seenFree []pgid
	i := 0
	for i < len(stream) {
		switch stream[i].tag {
		case flTagFree:
			seenFree = append(seenFree, pgid(stream[i].val))
			i++
		case flTagPending:
			// 组头：连续两个 PENDING，先是 txid，再是页号个数，
			// 后面跟 count 个 flTagFree（可跨页）。
			if i+1 >= len(stream) || stream[i+1].tag != flTagPending {
				panic(errBadPage)
			}
			count := int(stream[i+1].val)
			i += 2
			for j := 0; j < count; j++ {
				if i >= len(stream) || stream[i].tag != flTagFree {
					panic(errBadPage)
				}
				seenFree = append(seenFree, pgid(stream[i].val))
				i++
			}
		default:
			panic(errBadPage)
		}
	}
	sort.Slice(seenFree, func(i, j int) bool { return seenFree[i] < seenFree[j] })
	f.freeIDs = dedupPgids(seenFree)
	for _, id := range f.freeIDs {
		f.cache[id] = true
	}
}

// chunk 把当前状态序列化成带标签的 token 流，再按页容量打包成多页。
// 不要求一个 pending 组原子地落在单页内——长寿命读者可能让单个组
// 积累成百上千个页号，必须允许跨页；解析端按组头的 count 顺序读取，
// 组在页边界处自然延续。每页第一个 token 是 next 指针（这里先占位，
// 由 buildFreelist 分配完页号后回填）。
func (f *freelist) chunk() [][]freelistToken {
	// 1. 构造完整的逻辑 token 流（不含每页的 next 头）。
	var stream []freelistToken
	for _, id := range f.freeIDs {
		stream = append(stream, freelistToken{flTagFree, uint64(id)})
	}
	tids := make([]txid, 0, len(f.pending))
	for t := range f.pending {
		tids = append(tids, t)
	}
	sortTxids(tids)
	for _, t := range tids {
		ids := f.pending[t]
		stream = append(stream,
			freelistToken{flTagPending, uint64(t)},
			freelistToken{flTagPending, uint64(len(ids))},
		)
		for _, id := range ids {
			stream = append(stream, freelistToken{flTagFree, uint64(id)})
		}
	}

	// 2. 按页容量切分。next 头按最大 varint 预留空间。
	const nextReserve = 1 + 10 // tag + 最大 uvarint
	capBytes := pageBodySize - nextReserve

	var pages [][]freelistToken
	var cur []freelistToken
	curLen := 0
	flush := func() {
		if len(cur) > 0 {
			pages = append(pages, cur)
			cur = nil
			curLen = 0
		}
	}
	for _, tok := range stream {
		tl := 1 + uvarintLen(tok.val)
		if curLen+tl > capBytes {
			flush()
		}
		cur = append(cur, tok)
		curLen += tl
	}
	flush()
	if len(pages) == 0 {
		// 空清单也写一页，让 meta 始终指向合法页。
		pages = [][]freelistToken{{}}
	}
	// 3. 回填 next 指针（链尾为 0；中间页先占位，buildFreelist 填真值）。
	for i := range pages {
		next := pgid(0)
		if i+1 < len(pages) {
			next = ^pgid(0)
		}
		pages[i] = append([]freelistToken{{flTagNext, uint64(next)}}, pages[i]...)
	}
	return pages
}

func dedupPgids(s []pgid) []pgid {
	if len(s) < 2 {
		return s
	}
	out := s[:1]
	for _, v := range s[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}
