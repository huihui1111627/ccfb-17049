// Package kv 是面向断电场景的单文件嵌入式有序键值库。
//
// 数据组织成 B+ 树。写事务永远不覆盖旧页：受影响的叶子页被复制成
// 新页，沿根路径的每一层内部节点也各自复制一份，提交时先把新页和
// 新空闲清单全部落盘并 fsync，最后才在两个 meta 页之间切换根指针。
// 断电只会让最后一次 meta 切换不完整（CRC 校验失败即丢弃），上一
// 版 meta 指向的树始终自洽。
//
// 读事务持有打开瞬间的根快照，与并发写事务完全不互斥；老版本树里
// 仍被读者引用的页登记在 freelist 的 pending 组里，等读者关闭后才
// 能复用。
package kv

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"buoykv/cmpkv"
)

var (
	// ErrClosed 表示数据库已关闭。
	ErrClosed = errors.New("buoykv: database closed")
	// ErrConflict 表示已有写事务在进行（同一时刻只允许一个写事务）。
	ErrConflict = errors.New("buoykv: write transaction already in progress")
	// ErrKeyTooLarge 表示单键或单值大到一页放不下（当前不做溢出页）。
	ErrKeyTooLarge = errors.New("buoykv: key/value pair too large for one page")
	// ErrReadOnly 表示在只读打开的库上发起写事务。
	ErrReadOnly = errors.New("buoykv: database opened read-only")
)

// Config 是 Open 的可选项。零值即可直接使用。
type Config struct {
	// Comparator 指定键比较器；nil 表示字节序。建库比较器的名字会
	// 持久化，之后打开必须传同名比较器。
	Comparator cmpkv.Comparator
	// ReadOnly 以只读方式打开，要求文件已经存在。
	ReadOnly bool
	// NoSync 跳过 fsync。仅用于压力测试加速；生产环境断电保护会失效。
	NoSync bool
}

// DB 是一个打开的数据库文件。
type DB struct {
	path   string
	f      *os.File
	ro     bool
	noSync bool

	metaMu sync.Mutex // 保护 meta / freelist / 文件扩容
	meta   *meta
	fl     *freelist

	// pageTotal 是文件当前物理页数，独立于 meta 保存，保证恢复阶段
	// （meta 尚未解析）也能做页号边界检查。用原子变量：写事务 grow 会
	// 更新它，而读路径 readPageRaw 无 metaMu 读取，必须无锁并发安全。
	pageTotal atomic.Uint64

	cmp cmpkv.Comparator

	writeMu sync.Mutex // 全局只允许一个写事务
	writing bool

	readerMu sync.Mutex
	readers  map[uint64]*ReadTx
	nextRID  uint64

	// pageCache 是只读页缓存。COW 的核心性质是：一个物理页 ID 的内容
	// 一旦写入就永不就地修改——任何"改动"都产生一个带新 ID 的新页。
	// 因此缓存里的页对所有版本的读者都同样有效，无需按版本失效，
	// 用 RWMutex 让多个读者并发命中，读吞吐才能随读者数线性扩展。
	// 写事务持 metaMu 时顺带写入缓存，读者只持读锁查询，互不阻塞。
	cacheMu   sync.RWMutex
	pageCache map[pgid][]byte
	cacheHits atomic.Uint64
	cacheMiss atomic.Uint64

	// 累计统计，原子读写。
	commits      atomic.Uint64
	pagesWritten atomic.Uint64
	pagesFreed   atomic.Uint64

	// 提交历史环形缓冲（网页需求 4）。
	histMu  sync.Mutex
	history []CommitInfo

	closed atomic.Bool
}

const historyCap = 256

// Open 打开（或创建）path 上的数据库。
func Open(path string, cfg Config) (*DB, error) {
	cmp := cfg.Comparator
	if cmp == nil {
		cmp = cmpkv.Bytewise{}
	}
	cmpkv.MustName(cmp)

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if cfg.ReadOnly {
		// 重新以只读打开，去掉 O_CREATE 语义。
		_ = f.Close()
		f, err = os.Open(path)
		if err != nil {
			return nil, err
		}
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	db := &DB{
		path:      path,
		f:         f,
		ro:        cfg.ReadOnly,
		noSync:    cfg.NoSync,
		cmp:       cmp,
		fl:        newFreelist(),
		readers:   map[uint64]*ReadTx{},
		pageCache: map[pgid][]byte{},
	}

	if fi.Size() == 0 {
		if cfg.ReadOnly {
			_ = f.Close()
			return nil, fmt.Errorf("buoykv: %s does not exist and ReadOnly set", path)
		}
		if err := db.initNew(cmp.Name()); err != nil {
			_ = f.Close()
			return nil, err
		}
	} else {
		if err := db.loadExisting(cmp.Name()); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return db, nil
}

func (db *DB) initNew(cmpName string) error {
	// 两页 meta，一个空的 freelist 页，一个空叶子作为根。
	db.pageTotal.Store(4)
	db.meta = &meta{txid: 0, root: 0, freelist: 2, totalPages: 4, cmpName: cmpName}
	rootBuf := make([]byte, pageSize)
	encodeLeaf(rootBuf, 0, nil)
	if err := db.pwrite(3, rootBuf); err != nil {
		return err
	}
	db.meta.root = 3
	flBuf := make([]byte, pageSize)
	encodeFreelist(flBuf, []freelistToken{{flTagNext, 0}})
	if err := db.pwrite(2, flBuf); err != nil {
		return err
	}
	if err := db.writeMeta(0); err != nil {
		return err
	}
	if err := db.writeMeta(1); err != nil {
		return err
	}
	return db.sync()
}

func (db *DB) loadExisting(wantCmp string) error {
	fi, err := db.f.Stat()
	if err != nil {
		return err
	}
	if fi.Size()%pageSize != 0 {
		return fmt.Errorf("%w: file size %d not multiple of page size", errBadPage, fi.Size())
	}
	total := pgid(fi.Size() / pageSize)
	if total < 2 {
		return errBadPage
	}
	db.pageTotal.Store(uint64(total))
	// 双 meta 取 txid 更大的有效者；两份都坏则拒绝打开。
	var m0, m1 *meta
	buf0, err := db.readPageRaw(0)
	if err == nil {
		m0, _ = decodeMeta(buf0)
	}
	buf1, err := db.readPageRaw(1)
	if err == nil {
		m1, _ = decodeMeta(buf1)
	}
	switch {
	case m0 != nil && m1 != nil:
		if m1.txid > m0.txid {
			db.meta = m1
		} else {
			db.meta = m0
		}
	case m0 != nil:
		db.meta = m0
	case m1 != nil:
		db.meta = m1
	default:
		return fmt.Errorf("%w: both meta pages invalid", errBadPage)
	}
	if db.meta.cmpName != wantCmp {
		return fmt.Errorf("%w: file uses %q, opened with %q",
			cmpkv.ErrComparatorMismatch, db.meta.cmpName, wantCmp)
	}
	if db.meta.totalPages != uint64(total) {
		return fmt.Errorf("%w: meta totalPages=%d but file has %d pages",
			errBadPage, db.meta.totalPages, total)
	}
	// 重新加载 freelist；重启后没有读者，pending 全部归入 free。
	if db.meta.freelist != 0 {
		tokens, _, err := db.readFreelistChain(db.meta.freelist)
		if err != nil {
			return err
		}
		db.fl.load(tokens)
	}
	return nil
}

// Close 等待所有事务结束并关闭文件。
func (db *DB) Close() error {
	if !db.closed.CompareAndSwap(false, true) {
		return ErrClosed
	}
	db.writeMu.Lock()
	db.readerMu.Lock()
	defer db.readerMu.Unlock()
	defer db.writeMu.Unlock()
	return db.f.Close()
}

func (db *DB) sync() error {
	if db.noSync {
		return nil
	}
	return db.f.Sync()
}

func (db *DB) checkOpen() error {
	if db.closed.Load() {
		return ErrClosed
	}
	return nil
}

// --- 物理页读写 ------------------------------------------------------------

// readPageRaw 读一页原始字节。边界检查用文件实际页数而不是 meta——
// 打开库的恢复阶段 meta 可能还没解析出来。优先走只读页缓存。
func (db *DB) readPageRaw(id pgid) ([]byte, error) {
	if db.pageTotal.Load() == 0 || uint64(id) >= db.pageTotal.Load() {
		return nil, fmt.Errorf("%w: %d", errPageNotFound, id)
	}
	db.cacheMu.RLock()
	if cached, ok := db.pageCache[id]; ok {
		db.cacheMu.RUnlock()
		db.cacheHits.Add(1)
		// 缓存页是不可变的，直接共享底层数组；调用方只读不写。
		return cached, nil
	}
	db.cacheMu.RUnlock()

	buf := make([]byte, pageSize)
	if _, err := db.f.ReadAt(buf, int64(id)*pageSize); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// 升级到写锁放入缓存。可能已被别的 goroutine 抢先填入，无所谓——
	// 同 ID 内容必然相同，覆盖结果等价。
	db.cacheMu.Lock()
	db.pageCache[id] = buf
	db.cacheMiss.Add(1)
	db.cacheMu.Unlock()
	return buf, nil
}

// cachePage 把一个本次新写的页放进缓存。仅写事务在持 metaMu 时调用。
func (db *DB) cachePage(id pgid, buf []byte) {
	db.cacheMu.Lock()
	db.pageCache[id] = buf
	db.cacheMu.Unlock()
}

// evictPages 从缓存删除指定页。写事务释放旧页后调用，把缓存占用
// 控制在当前可达页规模附近。
func (db *DB) evictPages(ids []pgid) {
	if len(ids) == 0 {
		return
	}
	db.cacheMu.Lock()
	for _, id := range ids {
		delete(db.pageCache, id)
	}
	db.cacheMu.Unlock()
}

// readPage 读页并校验类型。读事务路径使用。
func (db *DB) readPage(id pgid, typ uint16) ([]byte, error) {
	buf, err := db.readPageRaw(id)
	if err != nil {
		return nil, err
	}
	if err := verifyPage(buf, typ); err != nil {
		return nil, fmt.Errorf("page %d: %w", id, err)
	}
	return buf, nil
}

func (db *DB) pwrite(id pgid, buf []byte) error {
	if len(buf) != pageSize {
		return errBadPage
	}
	_, err := db.f.WriteAt(buf, int64(id)*pageSize)
	return err
}

// grow 把文件扩大 need 页，返回新页号区间（按升序）。
func (db *DB) grow(need int) []pgid {
	from := pgid(db.meta.totalPages)
	ids := make([]pgid, need)
	for i := range ids {
		ids[i] = from + pgid(i)
	}
	db.meta.totalPages += uint64(need)
	db.pageTotal.Store(db.meta.totalPages)
	// 用一次截断扩容；空洞在首次写入时才真正分配块。
	if err := db.f.Truncate(int64(db.meta.totalPages) * pageSize); err != nil {
		panic(err)
	}
	return ids
}

// alloc 在写事务提交阶段取一个页号，优先复用空闲页。
func (db *DB) allocLocked() pgid {
	if id := db.fl.allocate(); id != 0 {
		return id
	}
	return db.grow(1)[0]
}

func (db *DB) readFreelistChain(head pgid) ([][]freelistToken, []pgid, error) {
	var pages [][]freelistToken
	var ids []pgid
	seen := map[pgid]bool{}
	cur := head
	for cur != 0 {
		if seen[cur] {
			return nil, nil, fmt.Errorf("%w: freelist cycle at %d", errBadPage, cur)
		}
		seen[cur] = true
		ids = append(ids, cur)
		buf, err := db.readPage(cur, pageFreelist)
		if err != nil {
			return nil, nil, err
		}
		toks, err := parseFreelist(buf)
		if err != nil {
			return nil, nil, err
		}
		if len(toks) == 0 || toks[0].tag != flTagNext {
			return nil, nil, errBadPage
		}
		pages = append(pages, toks)
		cur = pgid(toks[0].val)
	}
	return pages, ids, nil
}

// writeMeta 写指定 slot 的 meta 页（slot 0/1 轮流使用）。
func (db *DB) writeMeta(slot pgid) error {
	buf := make([]byte, pageSize)
	encodeMeta(buf, db.meta)
	return db.pwrite(slot, buf)
}

// Comparator 返回库使用的比较器。
func (db *DB) Comparator() cmpkv.Comparator { return db.cmp }
