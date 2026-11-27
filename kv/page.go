package kv

import (
	"encoding/binary"
	"errors"
	"hash/crc64"
)

// 物理页布局（全部小端序）：
//
//	偏移 0  uint16 页类型
//	偏移 2  uint16 条目数 count（叶子=键值对数，分支=孩子数）
//	偏移 4  uint32 保留
//	偏移 8  uint64 CRC64（覆盖页类型..页尾，crc 字段本身按 0 参与）
//	偏移 16 ...    页体
//
// 分支页页体前 8 字节存子树键总数（uint64）；
// 叶子页页体前 8 字节存右侧相邻叶子页号（0 表示最右叶子）。
//
// 页类型：
//
//	metaPage     数据库元信息（root、freelist 头、txid、比较器名）
//	branchPage   B+ 树内部节点，count 个孩子，count-1 个分隔键
//	leafPage     B+ 树叶子节点，count 个键值对
//	freelistPage 空闲/待释放页号清单，页体是带标签的整数流
const (
	pageSize = 1 << 12 // 4096

	pageHeaderSize = 16
	pageBodySize   = pageSize - pageHeaderSize

	pageInvalid  uint16 = 0
	pageMeta     uint16 = 1
	pageBranch   uint16 = 2
	pageLeaf     uint16 = 3
	pageFreelist uint16 = 4
)

var (
	errBadPage      = errors.New("buoykv: malformed page on disk")
	errChecksum     = errors.New("buoykv: page checksum mismatch")
	errPageNotFound = errors.New("buoykv: page id out of file range")
	errPageType     = errors.New("buoykv: unexpected page type")
)

var crcTable = crc64.MakeTable(crc64.ISO)

// pageChecksum 计算 CRC，覆盖除 crc 字段（偏移 8..16）外的整页，
// 包括页头标志位和页体——复用旧页时尾部残留的旧字节也必须被纳入，
// 否则半页新数据能通过校验。实现不得就地修改 buf。
func pageChecksum(buf []byte) uint64 {
	h := crc64.New(crcTable)
	h.Write(buf[:8])
	h.Write(buf[16:])
	return h.Sum64()
}

func pageTypeOf(buf []byte) uint16 { return binary.LittleEndian.Uint16(buf[0:]) }

func pageCountOf(buf []byte) uint16 { return binary.LittleEndian.Uint16(buf[2:]) }

func setPageHeader(buf []byte, typ uint16, count uint16) {
	binary.LittleEndian.PutUint16(buf[0:], typ)
	binary.LittleEndian.PutUint16(buf[2:], count)
	binary.LittleEndian.PutUint32(buf[4:], 0)
	binary.LittleEndian.PutUint64(buf[8:], 0)
}

// sealPage 填 CRC。调用方写完页体后必须调用一次。
func sealPage(buf []byte) {
	binary.LittleEndian.PutUint64(buf[8:], 0)
	binary.LittleEndian.PutUint64(buf[8:], pageChecksum(buf))
}

// verifyPage 校验 CRC 和类型。want 传 0 表示不检查类型。
func verifyPage(buf []byte, want uint16) error {
	if len(buf) != pageSize {
		return errBadPage
	}
	got := binary.LittleEndian.Uint64(buf[8:])
	wantCRC := pageChecksum(buf)
	if got != wantCRC {
		return errChecksum
	}
	if want != 0 && pageTypeOf(buf) != want {
		return errPageType
	}
	return nil
}

// --- 分支节点编码 ----------------------------------------------------------
//
// 页体：uint64 子树键总数；count 个孩子页号（uint64）；随后 count-1
// 个分隔键，每个键前缀 uvarint 长度再跟原始字节。

const branchBodyPrefix = 8 // subtree count

func branchSubtreeCount(buf []byte) uint64 {
	return binary.LittleEndian.Uint64(buf[pageHeaderSize:])
}

func branchChildAt(buf []byte, idx int) pgid {
	off := branchBodyPrefix + idx*8
	return pgid(binary.LittleEndian.Uint64(buf[pageHeaderSize+off:]))
}

// branchKeyOffsets 返回所有分隔键在页内的绝对偏移。
func branchKeyOffsets(buf []byte, count int) []int {
	off := pageHeaderSize + branchBodyPrefix + count*8
	out := make([]int, 0, count-1)
	for i := 0; i < count-1; i++ {
		out = append(out, off)
		n, w := binary.Uvarint(buf[off:])
		off += w + int(n)
	}
	return out
}

func branchKeyAt(buf []byte, off int) []byte {
	n, w := binary.Uvarint(buf[off:])
	return buf[off+w : off+w+int(n)]
}

// encodeBranch 把孩子页号和分隔键写进 buf（孩子数 = 键数+1）。
func encodeBranch(buf []byte, subtreeCount uint64, children []pgid, keys [][]byte) {
	setPageHeader(buf, pageBranch, uint16(len(children)))
	body := buf[pageHeaderSize:]
	binary.LittleEndian.PutUint64(body[0:], subtreeCount)
	off := branchBodyPrefix
	for _, c := range children {
		binary.LittleEndian.PutUint64(body[off:], uint64(c))
		off += 8
	}
	for _, k := range keys {
		off += binary.PutUvarint(body[off:], uint64(len(k)))
		off += copy(body[off:], k)
	}
	sealPage(buf)
}

func branchSize(children int, keys [][]byte) int {
	n := pageHeaderSize + branchBodyPrefix + children*8
	for _, k := range keys {
		n += uvarintLen(uint64(len(k))) + len(k)
	}
	return n
}

// --- 叶子节点编码 ----------------------------------------------------------
//
// 页体：uint64 右邻叶子页号（0=最右）；随后 count 个键值对，每条：
// uvarint 键长、键、uvarint 值长、值。

const leafBodyPrefix = 8 // next leaf pointer

func leafNext(buf []byte) pgid {
	return pgid(binary.LittleEndian.Uint64(buf[pageHeaderSize:]))
}

func leafScan(buf []byte, fn func(k, v []byte) bool) {
	body := buf[pageHeaderSize+leafBodyPrefix:]
	count := int(pageCountOf(buf))
	off := 0
	for i := 0; i < count; i++ {
		kl, w1 := binary.Uvarint(body[off:])
		off += w1
		k := body[off : off+int(kl)]
		off += int(kl)
		vl, w2 := binary.Uvarint(body[off:])
		off += w2
		v := body[off : off+int(vl)]
		off += int(vl)
		if !fn(k, v) {
			return
		}
	}
}

func leafFirstKey(buf []byte) []byte {
	var first []byte
	leafScan(buf, func(k, _ []byte) bool {
		first = k
		return false
	})
	return first
}

func encodeLeaf(buf []byte, next pgid, pairs []kvPair) {
	setPageHeader(buf, pageLeaf, uint16(len(pairs)))
	body := buf[pageHeaderSize:]
	binary.LittleEndian.PutUint64(body[0:], uint64(next))
	off := leafBodyPrefix
	for _, p := range pairs {
		off += binary.PutUvarint(body[off:], uint64(len(p.key)))
		off += copy(body[off:], p.key)
		off += binary.PutUvarint(body[off:], uint64(len(p.value)))
		off += copy(body[off:], p.value)
	}
	sealPage(buf)
}

func leafSize(pairs []kvPair) int {
	n := pageHeaderSize + leafBodyPrefix
	for _, p := range pairs {
		n += uvarintLen(uint64(len(p.key))) + len(p.key)
		n += uvarintLen(uint64(len(p.value))) + len(p.value)
	}
	return n
}

// --- 空闲清单编码（带标签整数流） ------------------------------------------
//
// 标签：
//
//	1  next 页号（0 表示链尾，每页至多一个，放在最前面）
//	2  普通空闲页号
//	3  待释放组：连续两个，先是 txid，再是组内页号个数；后面跟页号
const (
	flTagNext    = 1
	flTagFree    = 2
	flTagPending = 3
)

// encodeFreelist 把已经切好页的一段带标签整数流写进一个清单页。
// 调用方保证 toks 的编码长度能放进页体，且第一个标签是 flTagNext。
func encodeFreelist(buf []byte, toks []freelistToken) {
	setPageHeader(buf, pageFreelist, 0)
	body := buf[pageHeaderSize:]
	off := 0
	for _, t := range toks {
		body[off] = t.tag
		off++
		off += binary.PutUvarint(body[off:], t.val)
	}
	sealPage(buf)
}

// freelistToken 是解析出的一个标签整数。
type freelistToken struct {
	tag byte
	val uint64
}

func parseFreelist(buf []byte) ([]freelistToken, error) {
	if err := verifyPage(buf, pageFreelist); err != nil {
		return nil, err
	}
	body := buf[pageHeaderSize:]
	var toks []freelistToken
	off := 0
	for off < len(body) {
		tag := body[off]
		if tag == 0 {
			break // 页尾零填充，合法结束
		}
		off++
		v, w := binary.Uvarint(body[off:])
		if w <= 0 || off+w > len(body) {
			return nil, errBadPage
		}
		off += w
		toks = append(toks, freelistToken{tag, v})
	}
	return toks, nil
}

func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}
