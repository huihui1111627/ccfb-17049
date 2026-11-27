package cmpkv

import "testing"

func TestBytewise(t *testing.T) {
	c := Bytewise{}
	cases := []struct {
		a, b string
		want int // 期望符号：-1 / 0 / 1
	}{
		{"a", "b", -1}, {"b", "a", 1}, {"abc", "abc", 0},
		{"ab", "abc", -1}, {"\x00", "\xff", -1}, {"", "a", -1},
	}
	for _, tc := range cases {
		got := c.Compare([]byte(tc.a), []byte(tc.b))
		if sign(got) != tc.want {
			t.Errorf("bytewise(%q,%q)=%d want %d", tc.a, tc.b, got, tc.want)
		}
	}
	if c.Name() != "bytewise" {
		t.Errorf("name=%q", c.Name())
	}
}

func TestNumeric(t *testing.T) {
	c := Numeric{}
	// 数字序：2 < 10 < 100，字节序里 10 < 100 < 2 恰好相反。
	nums := []string{"2", "10", "100", "9", "12345", "1"}
	// 期望按数值升序。
	want := []string{"1", "2", "9", "10", "100", "12345"}
	// 简单插入排序验证比较结果。
	for i := 1; i < len(nums); i++ {
		for j := i; j > 0 && c.Compare([]byte(nums[j]), []byte(nums[j-1])) < 0; j-- {
			nums[j], nums[j-1] = nums[j-1], nums[j]
		}
	}
	for i := range want {
		if nums[i] != want[i] {
			t.Fatalf("numeric order=%v want %v", nums, want)
		}
	}
	// 非数字键退化为字节序，且与数字键混排时不 panic、有全序。
	if c.Compare([]byte("abc"), []byte("abc")) != 0 {
		t.Error("equal non-numeric should be 0")
	}
	_ = c.Compare([]byte("abc"), []byte("123"))
	_ = c.Compare([]byte("123"), []byte("abc"))
	if c.Name() != "numeric" {
		t.Errorf("name=%q", c.Name())
	}
}

func TestCaseInsensitive(t *testing.T) {
	c := CaseInsensitive{}
	// 设计语义：先按折叠后的 ASCII 大小写不敏感序比较；折叠后仍相等
	// 但原始字节不同的键（"A" vs "a"）是两个不同的键，用字节序决胜，
	// 保证严格全序。
	cases := []struct {
		a, b string
		want int
	}{
		{"apple", "apple", 0},
		{"apple", "Banana", -1}, // 折叠后 apple < banana
		{"Banana", "apple", 1},
		{"APP", "apple", -1}, // 折叠后 "app" < "apple"（前缀更短）
		{"APPLE", "apple", sign(Bytewise{}.Compare([]byte("APPLE"), []byte("apple")))},
	}
	for _, tc := range cases {
		if sign(c.Compare([]byte(tc.a), []byte(tc.b))) != tc.want {
			t.Errorf("caseinsens(%q,%q) want %d", tc.a, tc.b, tc.want)
		}
	}
	// 严格全序：任意两个不同输入都能确定方向，且排序结果稳定。
	if c.Compare([]byte("A"), []byte("a")) == 0 {
		t.Error(`"A" and "a" must remain distinct keys`)
	}
	if c.Name() != "case-insensitive" {
		t.Errorf("name=%q", c.Name())
	}
}

func TestRegisterAndGet(t *testing.T) {
	// 重复注册同名比较器，语义一致时不 panic；语义冲突时 panic。
	Register(Bytewise{})
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("re-registering different comparator under same name should panic")
			}
		}()
		Register(conflictingBytewise{})
	}()
	if got := Get("bytewise"); got == nil || got.Name() != "bytewise" {
		t.Error("Get failed to return registered comparator")
	}
	if Get("does-not-exist") != nil {
		t.Error("Get unknown name should return nil")
	}
}

// conflictingBytewise 与 Bytewise 同名但 Compare 语义相反。
type conflictingBytewise struct{}

func (conflictingBytewise) Name() string { return "bytewise" }
func (conflictingBytewise) Compare(a, b []byte) int {
	return -Bytewise{}.Compare(a, b)
}

func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}
