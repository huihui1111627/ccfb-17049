// Package cmpkv 定义键比较器以及比较器注册表。
//
// 建库时选择的比较器名字会写进文件头，之后打开同一个库时必须提供
// 同名比较器，否则 Open 返回 ErrComparatorMismatch。
package cmpkv

import (
	"errors"
	"strconv"
	"sync"
)

// Comparator 决定键的全序。实现必须是确定的：同样的两个键永远返回
// 同样的结果。Compare 返回负数/零/正数分别表示 a<b、a==b、a>b。
//
// Name 必须是稳定的短标识符（会被持久化到文件里），一旦某个库用它
// 建过库，名字和语义都不能再改。
type Comparator interface {
	Name() string
	Compare(a, b []byte) int
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Comparator{}

	// ErrComparatorMismatch 表示打开库时拿到的比较器和建库时的不一致。
	ErrComparatorMismatch = errors.New("buoykv: comparator mismatch: library was created with a different comparator")
)

// Register 注册一个比较器。重复注册同名比较器会被忽略（允许各包 init
// 重复执行），但同名不同实现会 panic，避免静默用错比较器。
func Register(c Comparator) {
	if c == nil {
		panic("buoykv: cannot register nil comparator")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if old, ok := registry[c.Name()]; ok {
		if old.Compare([]byte{1}, []byte{2}) != c.Compare([]byte{1}, []byte{2}) {
			panic("buoykv: comparator re-registered with different semantics: " + c.Name())
		}
		return
	}
	registry[c.Name()] = c
}

// Get 按名字取已注册比较器，不存在返回 nil。
func Get(name string) Comparator {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return registry[name]
}

// --- 内置比较器 -----------------------------------------------------------

// Bytewise 按字节字典序比较，也是默认比较器。
type Bytewise struct{}

func (Bytewise) Name() string { return "bytewise" }
func (Bytewise) Compare(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return len(a) - len(b)
}

// Numeric 把键解析成无符号十进制整数，按数值大小比较；无法解析的键
// 排在合法数字键之前，并在彼此之间退回字节序，保证全序。
type Numeric struct{}

func (Numeric) Name() string { return "numeric" }
func (Numeric) Compare(a, b []byte) int {
	na, oka := parseUint(a)
	nb, okb := parseUint(b)
	switch {
	case !oka && !okb:
		return Bytewise{}.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	case na < nb:
		return -1
	case na > nb:
		return 1
	default:
		return 0
	}
}

// CaseInsensitive 先按不区分大小写的字节序比较；大小写折叠后相等时
// 再按原始字节序决胜，保证 "A" 和 "a" 仍然是两个不同的键且顺序确定。
type CaseInsensitive struct{}

func (CaseInsensitive) Name() string { return "case-insensitive" }
func (CaseInsensitive) Compare(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		ca, cb := lowerASCII(a[i]), lowerASCII(b[i])
		if ca != cb {
			return int(ca) - int(cb)
		}
	}
	if d := len(a) - len(b); d != 0 {
		return d
	}
	return Bytewise{}.Compare(a, b)
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func parseUint(k []byte) (uint64, bool) {
	if len(k) == 0 {
		return 0, false
	}
	// 手写解析，strconv.ParseUint 在超长字符串上要分配错误对象。
	var n uint64
	for _, c := range k {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if n > (^uint64(0)-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func init() {
	Register(Bytewise{})
	Register(Numeric{})
	Register(CaseInsensitive{})
}

// MustName 仅供包内断言使用的小工具。
func MustName(c Comparator) string {
	if c == nil {
		panic("buoykv: nil comparator")
	}
	name := c.Name()
	if name == "" {
		panic("buoykv: comparator with empty name")
	}
	if _, err := strconv.Unquote("\"" + name + "\""); err != nil && name != "" {
		// 只是拦一下带怪字符的名字，避免把文件头写坏。
		panic("buoykv: comparator name must be a simple identifier: " + name)
	}
	return name
}
