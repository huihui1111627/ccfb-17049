package kv

import (
	"encoding/binary"
	"sort"

	"buoykv/cmpkv"
)

type pgid uint64
type txid uint64

// kvPair 是叶子里的一个键值对。
type kvPair struct {
	key   []byte
	value []byte
}

// node 是写事务期间在内存里展开的 B+ 树节点。读事务不经过 node，
// 直接解析磁盘页，因此读者再多也不会让内存随读者数增长。
//
// 写事务用懒加载：打开时只物化根，分支节点记录孩子的物理页号
// childIDs 但不递归展开，descend 走到哪个孩子才 loadNode 哪个。
// 这样一次写事务的内存和页读取量只与树高成正比，而不是整棵树的规模，
// 小内存板子上也能跑。
type node struct {
	pgid     pgid  // 旧页号；spill 之后被换成新页号
	parent   *node // 根的 parent 为 nil
	isLeaf   bool
	keys     [][]byte // 叶子：每个键对应 pairs[i]；分支：分隔键，长度 = len(children)-1
	pairs    []kvPair // 仅叶子
	children []*node  // 仅分支，按需物化；未物化的槽位为 nil
	childIDs []pgid   // 仅分支，与逻辑孩子等长，children[i]==nil 时用 childIDs[i]
	count    uint64   // 子树键总数，用于 PrefixCount 免遍历
	dirty    bool

	// spillRefs 仅叶子使用：本次提交物化后该叶子对应的物理页序列
	// （一页放不下时分裂成多页）。
	spillRefs []childRef
}

func (n *node) keyIndex(cmp cmpkv.Comparator, key []byte) int {
	return sort.Search(len(n.keys), func(i int) bool {
		return cmp.Compare(n.keys[i], key) >= 0
	})
}

// --- meta 页 ---------------------------------------------------------------
//
// 页体固定字段（小端）：
//
//	 0  u64 magic
//	 8  u64 version
//	16  u64 txid        本次提交的事务号
//	24  u64 root        根页号
//	32  u64 freelist    空闲清单链头页号（0 表示空清单）
//	40  u64 totalPages 文件总页数
//	48  u16 cmpNameLen + 比较器名字
const (
	magic       uint64 = 0x42554f594b563100 // "BUOYKV1\0"
	formatVer   uint64 = 1
	metaBodyOff        = pageHeaderSize
	cmpNameOff         = metaBodyOff + 48
)

type meta struct {
	txid       txid
	root       pgid
	freelist   pgid
	totalPages uint64
	cmpName    string
}

func encodeMeta(buf []byte, m *meta) {
	setPageHeader(buf, pageMeta, 1)
	b := buf[metaBodyOff:]
	put64 := func(off int, v uint64) { binary.LittleEndian.PutUint64(b[off:], v) }
	put64(0, magic)
	put64(8, formatVer)
	put64(16, uint64(m.txid))
	put64(24, uint64(m.root))
	put64(32, uint64(m.freelist))
	put64(40, m.totalPages)
	binary.LittleEndian.PutUint16(b[48:], uint16(len(m.cmpName)))
	copy(b[50:], m.cmpName)
	sealPage(buf)
}

func decodeMeta(buf []byte) (*meta, error) {
	if err := verifyPage(buf, pageMeta); err != nil {
		return nil, err
	}
	b := buf[metaBodyOff:]
	get64 := func(off int) uint64 { return binary.LittleEndian.Uint64(b[off:]) }
	if get64(0) != magic {
		return nil, errBadPage
	}
	if get64(8) != formatVer {
		return nil, errBadPage
	}
	nameLen := int(binary.LittleEndian.Uint16(b[48:]))
	if 50+nameLen > len(b) {
		return nil, errBadPage
	}
	return &meta{
		txid:       txid(get64(16)),
		root:       pgid(get64(24)),
		freelist:   pgid(get64(32)),
		totalPages: get64(40),
		cmpName:    string(b[50 : 50+nameLen]),
	}, nil
}

func sortTxids(s []txid) {
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
}

func sortPgids(s []pgid) {
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
}
