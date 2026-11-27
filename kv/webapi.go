package kv

import (
	"encoding/binary"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"
)

// 本文件提供网页检视器需要的只读查询：叶子填充率分布、分层树结构、
// 键定位路径等。所有方法都基于一次性读路径，不登记长期读者、不影响
// 页回收。

// LeafStat 是单个叶子页的填充情况。
type LeafStat struct {
	ID        pgid    `json:"id"`
	Keys      int     `json:"keys"`
	UsedBytes int     `json:"used_bytes"`
	FillRatio float64 `json:"fill_ratio"` // 已用字节 / 可用页体
}

// LeafFill 返回当前树所有叶子页的填充率，按页号升序。
func (db *DB) LeafFill() ([]LeafStat, error) {
	if err := db.checkOpen(); err != nil {
		return nil, err
	}
	db.metaMu.Lock()
	root := db.meta.root
	db.metaMu.Unlock()

	var out []LeafStat
	var walk func(id pgid) error
	walk = func(id pgid) error {
		buf, err := db.readPage(id, 0)
		if err != nil {
			return err
		}
		switch pageTypeOf(buf) {
		case pageLeaf:
			used := leafUsedBytes(buf)
			out = append(out, LeafStat{
				ID:        id,
				Keys:      int(pageCountOf(buf)),
				UsedBytes: used,
				FillRatio: float64(used) / float64(pageBodySize),
			})
		case pageBranch:
			cnt := int(pageCountOf(buf))
			for i := 0; i < cnt; i++ {
				if err := walk(branchChildAt(buf, i)); err != nil {
					return err
				}
			}
		default:
			return errPageType
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return out, nil
}

// leafUsedBytes 统计叶子页体里键值数据实际占用的字节（含长度前缀）。
func leafUsedBytes(buf []byte) int {
	body := buf[pageHeaderSize+leafBodyPrefix:]
	off := 0
	count := int(pageCountOf(buf))
	for i := 0; i < count; i++ {
		kl, w1 := binary.Uvarint(body[off:])
		off += w1 + int(kl)
		vl, w2 := binary.Uvarint(body[off:])
		off += w2 + int(vl)
	}
	return off + leafBodyPrefix
}

// TreeNode 是网页画树用的一个节点。
type TreeNode struct {
	ID       pgid       `json:"id"`
	IsLeaf   bool       `json:"is_leaf"`
	Keys     int        `json:"keys"` // 叶子=键值对数，分支=分隔键数
	Children []TreeNode `json:"children"`
}

// Tree 返回当前树的分层结构（深度优先，可直接在网页逐层展开）。
func (db *DB) Tree() (*TreeNode, error) {
	if err := db.checkOpen(); err != nil {
		return nil, err
	}
	db.metaMu.Lock()
	root := db.meta.root
	db.metaMu.Unlock()
	return db.treeNode(root)
}

func (db *DB) treeNode(id pgid) (*TreeNode, error) {
	buf, err := db.readPage(id, 0)
	if err != nil {
		return nil, err
	}
	switch pageTypeOf(buf) {
	case pageLeaf:
		return &TreeNode{ID: id, IsLeaf: true, Keys: int(pageCountOf(buf))}, nil
	case pageBranch:
		n := &TreeNode{ID: id, IsLeaf: false, Keys: int(pageCountOf(buf)) - 1}
		cnt := int(pageCountOf(buf))
		for i := 0; i < cnt; i++ {
			child, err := db.treeNode(branchChildAt(buf, i))
			if err != nil {
				return nil, err
			}
			n.Children = append(n.Children, *child)
		}
		return n, nil
	default:
		return nil, errPageType
	}
}

// KeyLocation 是网页"按键查页"的结果。
type KeyLocation struct {
	Key   string `json:"key"`
	Leaf  pgid   `json:"leaf"`
	Path  []pgid `json:"path"`
	Found bool   `json:"found"`
}

// LocateKey 打开一个临时读快照，返回键所在叶子及根到叶子的页路径。
func (db *DB) LocateKey(key []byte) (*KeyLocation, error) {
	tx, err := db.BeginRead()
	if err != nil {
		return nil, err
	}
	defer tx.Close()
	leaf, path, found, err := tx.Locate(key)
	if err != nil {
		return nil, err
	}
	return &KeyLocation{
		Key:   string(key),
		Leaf:  leaf,
		Path:  append([]pgid(nil), path...),
		Found: found,
	}, nil
}

// PrefixCountOf 是网页前缀计数的便捷封装。
func (db *DB) PrefixCountOf(prefix []byte) (uint64, error) {
	tx, err := db.BeginRead()
	if err != nil {
		return 0, err
	}
	defer tx.Close()
	return tx.PrefixCount(prefix)
}

// ThroughputPoint 是读吞吐曲线的一个采样点。
type ThroughputPoint struct {
	Readers   int     `json:"readers"`
	Reads     int64   `json:"reads"`
	PerSecond float64 `json:"per_second"`
}

// MeasureReadThroughput 在 duration 内分别用 1..maxReaders 个并发读者
// 随机点查，返回每个读者数对应的每秒读次数。网页用它展示读吞吐随
// 读者数近似线性增长（各读者之间除页缓存读锁外没有争用）。
//
// 测量用真实存在的键集合；库为空时返回空切片。
func (db *DB) MeasureReadThroughput(maxReaders int, duration time.Duration) ([]ThroughputPoint, error) {
	if err := db.checkOpen(); err != nil {
		return nil, err
	}
	// 收集一批已存在的键作为点查样本。
	tx, err := db.BeginRead()
	if err != nil {
		return nil, err
	}
	var sample [][]byte
	_ = tx.Each(func(k, _ []byte) bool {
		sample = append(sample, k)
		return len(sample) < 500
	})
	tx.Close()
	if len(sample) == 0 {
		return nil, nil
	}

	var points []ThroughputPoint
	for n := 1; n <= maxReaders; n++ {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var total atomic.Int64
		for w := 0; w < n; w++ {
			wg.Add(1)
			go func(seed int) {
				defer wg.Done()
				rng := rand.New(rand.NewSource(int64(seed)*1000003 + 1))
				rtx, err := db.BeginRead()
				if err != nil {
					return
				}
				defer rtx.Close()
				for {
					select {
					case <-stop:
						return
					default:
					}
					k := sample[rng.Intn(len(sample))]
					if _, _, e := rtx.Get(k); e != nil {
						return
					}
					total.Add(1)
				}
			}(w)
		}
		time.Sleep(duration)
		close(stop)
		wg.Wait()
		reads := total.Load()
		points = append(points, ThroughputPoint{
			Readers:   n,
			Reads:     reads,
			PerSecond: float64(reads) / duration.Seconds(),
		})
	}
	return points, nil
}
