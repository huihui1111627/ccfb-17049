// Package inspect 是 buoykv 文件的独立验收检查器。
//
// 它刻意不 import 主库 buoykv/kv，而是在本包内重新声明文件格式的
// 全部常量、CRC 算法和页布局，直接对字节做解析。这样即使主库的读写
// 逻辑存在自洽性错误（读写双方犯同一个错），检查器也不会被带偏——
// 验收要求的就是一份站在库代码之外的第二意见。
//
// 检查的核心不变量：
//
//  1. 每个"在用"的树页恰好被一个上层分支节点引用（根除外，根不被
//     任何页引用）；
//  2. 空闲清单（free + pending）里的页不被任何树节点引用；
//  3. 在用树页、空闲清单页、清单自身占用页，加上两个 meta 页，其
//     并集恰好等于文件的全部物理页，不重不漏；
//  4. 所有页 CRC 正确、类型合法、分支/叶子的指针落在文件范围内且
//     不形成环；
//  5. 双 meta 中 txid 较大者为当前 meta，其 root/freelist 真实可达。
package inspect

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc64"
	"os"
)

// 下面这些常量是文件格式的独立重声明，必须与 kv 包保持一致，但
// 故意不通过 import 共享，保证检查的独立性。
const (
	pageSize       = 4096
	pageHeaderSize = 16

	pageMeta     = 1
	pageBranch   = 2
	pageLeaf     = 3
	pageFreelist = 4

	flTagNext    = 1
	flTagFree    = 2
	flTagPending = 3

	magic     uint64 = 0x42554f594b563100
	formatVer uint64 = 1
)

var crcTable = crc64.MakeTable(crc64.ISO)

// PageClass 是检查器对一个物理页的归类。
type PageClass string

const (
	ClassMeta     PageClass = "meta"
	ClassTree     PageClass = "tree"
	ClassFreelist PageClass = "freelist"
	ClassFree     PageClass = "free"
	ClassPending  PageClass = "pending"
	ClassOrphan   PageClass = "orphan"
	ClassCorrupt  PageClass = "corrupt"
)

// Meta 是从文件独立解析出的元信息。
type Meta struct {
	Slot       int
	TxID       uint64
	Root       uint64
	Freelist   uint64
	TotalPages uint64
	CmpName    string
	Valid      bool
}

// Report 是一次完整检查的结论。
type Report struct {
	Path        string
	TotalPages  uint64
	Current     Meta
	Previous    Meta
	Classes     map[uint64]PageClass
	TreePages   map[uint64]bool
	FreePages   map[uint64]bool
	Pending     map[uint64]uint64 // 页号 -> 释放它的事务号
	FlSelfPages map[uint64]bool
	RefCount    map[uint64]int // 每个树页被分支引用的次数
	LeafCount   int
	BranchCount int
	Errors      []string
}

// CheckFile 打开 path 并执行全部不变量检查。返回的 Report 即使有
// 错误也会尽量填满，便于诊断；err 非空当且仅当 Report.Errors 非空。
func CheckFile(path string) (*Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return CheckBytes(data, path)
}

// CheckBytes 对已读入内存的文件镜像做检查。
func CheckBytes(data []byte, path string) (*Report, error) {
	r := &Report{
		Path:        path,
		Classes:     map[uint64]PageClass{},
		TreePages:   map[uint64]bool{},
		FreePages:   map[uint64]bool{},
		Pending:     map[uint64]uint64{},
		FlSelfPages: map[uint64]bool{},
		RefCount:    map[uint64]int{},
	}
	if len(data)%pageSize != 0 {
		r.addf("file size %d is not a multiple of page size %d", len(data), pageSize)
		return r, r.toErr()
	}
	r.TotalPages = uint64(len(data) / pageSize)
	if r.TotalPages < 2 {
		r.addf("file has only %d pages, need at least 2 meta pages", r.TotalPages)
		return r, r.toErr()
	}

	page := func(id uint64) []byte {
		return data[id*pageSize : (id+1)*pageSize]
	}

	// 1. 解析两个 meta 槽。
	m0, ok0 := parseMeta(page(0), 0)
	m1, ok1 := parseMeta(page(1), 1)
	if !ok0 {
		r.addf("meta slot 0 invalid")
	}
	if !ok1 {
		r.addf("meta slot 1 invalid")
	}
	if !ok0 && !ok1 {
		return r, r.toErr()
	}
	switch {
	case ok0 && ok1:
		if m1.TxID >= m0.TxID {
			r.Current, r.Previous = m1, m0
		} else {
			r.Current, r.Previous = m0, m1
		}
	case ok0:
		r.Current = m0
	default:
		r.Current = m1
	}
	if r.Current.TotalPages != r.TotalPages {
		r.addf("current meta totalPages=%d but file has %d pages", r.Current.TotalPages, r.TotalPages)
	}
	r.Classes[0] = ClassMeta
	r.Classes[1] = ClassMeta

	// 2. 遍历当前根的树，收集可达页和引用计数。
	if err := r.walkTree(page, r.Current.Root); err != nil {
		r.addf("%v", err)
	}

	// 3. 解析空闲清单链。
	if err := r.walkFreelist(page, r.Current.Freelist); err != nil {
		r.addf("%v", err)
	}

	// 4. 全局分类并核对不重不漏。
	r.classifyAll()
	return r, r.toErr()
}

func (r *Report) addf(format string, args ...any) {
	r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
}

func (r *Report) toErr() error {
	if len(r.Errors) == 0 {
		return nil
	}
	return errors.New(joinErrors(r.Errors))
}

func joinErrors(es []string) string {
	out := "buoykv inspect failed:\n"
	for _, e := range es {
		out += "  - " + e + "\n"
	}
	return out
}

// --- CRC 与页头（独立实现） -------------------------------------------------

func checksum(b []byte) uint64 {
	h := crc64.New(crcTable)
	h.Write(b[:8])
	h.Write(b[16:])
	return h.Sum64()
}

func pageType(b []byte) uint16 { return binary.LittleEndian.Uint16(b[0:]) }
func pageCount(b []byte) uint16 {
	return binary.LittleEndian.Uint16(b[2:])
}

func verifyCRC(b []byte) bool {
	return binary.LittleEndian.Uint64(b[8:]) == checksum(b)
}

func parseMeta(b []byte, slot int) (Meta, bool) {
	if !verifyCRC(b) || pageType(b) != pageMeta {
		return Meta{}, false
	}
	body := b[pageHeaderSize:]
	get64 := func(off int) uint64 { return binary.LittleEndian.Uint64(body[off:]) }
	if get64(0) != magic || get64(8) != formatVer {
		return Meta{}, false
	}
	nameLen := int(binary.LittleEndian.Uint16(body[48:]))
	if 50+nameLen > len(body) {
		return Meta{}, false
	}
	return Meta{
		Slot:       slot,
		TxID:       get64(16),
		Root:       get64(24),
		Freelist:   get64(32),
		TotalPages: get64(40),
		CmpName:    string(body[50 : 50+nameLen]),
		Valid:      true,
	}, true
}

// --- 树遍历与引用计数 -------------------------------------------------------

func (r *Report) walkTree(page func(uint64) []byte, root uint64) error {
	seen := map[uint64]bool{}
	type frame struct {
		id    uint64
		depth int
	}
	queue := []frame{{root, 1}}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if f.id >= r.TotalPages {
			r.addf("tree references out-of-range page %d", f.id)
			continue
		}
		if seen[f.id] {
			r.addf("page %d reachable through more than one tree path (cycle/shared page)", f.id)
			continue
		}
		seen[f.id] = true
		b := page(f.id)
		if !verifyCRC(b) {
			r.addf("tree page %d has bad checksum", f.id)
			r.Classes[f.id] = ClassCorrupt
			continue
		}
		switch pageType(b) {
		case pageLeaf:
			r.LeafCount++
			r.TreePages[f.id] = true
		case pageBranch:
			r.BranchCount++
			r.TreePages[f.id] = true
			cnt := int(pageCount(b))
			// 布局：body 前 8 字节子树计数，然后 cnt 个孩子页号。
			base := pageHeaderSize + 8
			for i := 0; i < cnt; i++ {
				child := binary.LittleEndian.Uint64(b[base+i*8:])
				if child >= r.TotalPages {
					r.addf("branch page %d references out-of-range child %d", f.id, child)
					continue
				}
				r.RefCount[child]++
				queue = append(queue, frame{child, f.depth + 1})
			}
		default:
			r.addf("page %d in tree has unexpected type %d", f.id, pageType(b))
		}
	}
	if !seen[root] {
		r.addf("root page %d is not reachable", root)
	}
	return nil
}

// --- 空闲清单解析 -----------------------------------------------------------

type flToken struct {
	tag byte
	val uint64
}

func (r *Report) walkFreelist(page func(uint64) []byte, head uint64) error {
	if head == 0 {
		return nil
	}
	// 第一段：沿链校验每个清单页（CRC、类型、next 头），并把去掉
	// next 头的 token 拍平成一条跨页流。
	visited := map[uint64]bool{}
	var stream []flToken
	cur := head
	for cur != 0 {
		if cur >= r.TotalPages {
			return fmt.Errorf("freelist references out-of-range page %d", cur)
		}
		if visited[cur] {
			return fmt.Errorf("freelist chain cycles at page %d", cur)
		}
		visited[cur] = true
		r.FlSelfPages[cur] = true
		b := page(cur)
		if !verifyCRC(b) {
			return fmt.Errorf("freelist page %d has bad checksum", cur)
		}
		if pageType(b) != pageFreelist {
			return fmt.Errorf("freelist page %d has wrong type %d", cur, pageType(b))
		}
		toks, err := parseFLTokens(b)
		if err != nil {
			return fmt.Errorf("freelist page %d: %w", cur, err)
		}
		if len(toks) == 0 || toks[0].tag != flTagNext {
			return fmt.Errorf("freelist page %d missing next header", cur)
		}
		stream = append(stream, toks[1:]...) // 去掉本页 next 头
		cur = toks[0].val
	}

	// 第二段：跨页流式解析。pending 组允许在页边界处延续。
	i := 0
	for i < len(stream) {
		switch stream[i].tag {
		case flTagFree:
			id := stream[i].val
			if id >= r.TotalPages {
				r.addf("freelist lists out-of-range free page %d", id)
			} else if r.FreePages[id] {
				r.addf("free page %d listed more than once", id)
			} else {
				r.FreePages[id] = true
			}
			i++
		case flTagPending:
			if i+1 >= len(stream) || stream[i+1].tag != flTagPending {
				return errors.New("malformed pending group header")
			}
			txn := stream[i].val
			cnt := int(stream[i+1].val)
			i += 2
			for j := 0; j < cnt; j++ {
				if i >= len(stream) || stream[i].tag != flTagFree {
					return errors.New("truncated pending group across freelist pages")
				}
				id := stream[i].val
				if id >= r.TotalPages {
					r.addf("freelist lists out-of-range pending page %d", id)
				} else if _, dup := r.Pending[id]; dup {
					r.addf("pending page %d listed more than once", id)
				} else {
					r.Pending[id] = txn
				}
				i++
			}
		default:
			return fmt.Errorf("unknown freelist token tag %d", stream[i].tag)
		}
	}
	return nil
}

func parseFLTokens(b []byte) ([]flToken, error) {
	body := b[pageHeaderSize:]
	var toks []flToken
	off := 0
	for off < len(body) {
		tag := body[off]
		if tag == 0 {
			break // 页尾零填充
		}
		off++
		v, w := binary.Uvarint(body[off:])
		if w <= 0 || off+w > len(body) {
			return nil, errors.New("bad varint")
		}
		off += w
		toks = append(toks, flToken{tag, v})
	}
	return toks, nil
}

// classifyAll 把每个物理页归入恰好一个类别，并核对集合恒等式。
func (r *Report) classifyAll() {
	for id := uint64(0); id < r.TotalPages; id++ {
		switch {
		case id < 2:
			r.Classes[id] = ClassMeta
		case r.TreePages[id]:
			r.Classes[id] = ClassTree
		case r.FlSelfPages[id]:
			r.Classes[id] = ClassFreelist
		case r.FreePages[id]:
			r.Classes[id] = ClassFree
		case r.Pending[id] != 0:
			r.Classes[id] = ClassPending
		default:
			r.Classes[id] = ClassOrphan
		}
	}

	// 不变量 1：每个非根树页恰好被引用一次，根引用计数为 0。
	for id := range r.TreePages {
		refs := r.RefCount[id]
		if id == r.Current.Root {
			if refs != 0 {
				r.addf("root page %d is referenced %d times, expected 0", id, refs)
			}
			continue
		}
		if refs != 1 {
			r.addf("tree page %d has %d parent references, expected exactly 1", id, refs)
		}
	}

	// 不变量 2：清单里的页不得被任何树节点引用。
	for id := range r.FreePages {
		if r.TreePages[id] {
			r.addf("free page %d is also reachable from the tree", id)
		}
		if r.RefCount[id] != 0 {
			r.addf("free page %d still has %d tree references", id, r.RefCount[id])
		}
	}
	for id := range r.Pending {
		if r.TreePages[id] {
			r.addf("pending page %d is also reachable from the current tree", id)
		}
	}

	// 不变量 3：五类页面的并集恰好覆盖全部物理页（orphan 即代表漏洞）。
	var orphans []uint64
	for id, c := range r.Classes {
		if c == ClassOrphan {
			orphans = append(orphans, id)
		}
	}
	if len(orphans) > 0 {
		r.addf("%d pages are neither in tree, freelist, free, pending nor meta: %v",
			len(orphans), orphans)
	}

	// 额外核对：分类总数应等于物理页数。
	accounted := len(r.Classes)
	if uint64(accounted) != r.TotalPages {
		r.addf("accounted pages %d != total pages %d", accounted, r.TotalPages)
	}
}

// OK 返回检查是否全部通过。
func (r *Report) OK() bool { return len(r.Errors) == 0 }
