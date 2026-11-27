// Package web 提供 buoykv 文件内部状态的网页检视器。
//
// 它是一个标准库 net/http 服务，前端为单页原生 HTML/JS（无外部依赖，
// 适合浮标上的受限环境），通过一组 JSON 接口轮询库的运行时状态。
package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"buoykv/kv"
)

// Server 包装一个打开的数据库，暴露检视接口。
type Server struct {
	db *kv.DB
}

// New 创建检视服务器。
func New(db *kv.DB) *Server { return &Server{db: db} }

// Handler 返回注册好全部路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/leaves", s.handleLeaves)
	mux.HandleFunc("/api/tree", s.handleTree)
	mux.HandleFunc("/api/locate", s.handleLocate)
	mux.HandleFunc("/api/prefix", s.handlePrefix)
	mux.HandleFunc("/api/throughput", s.handleThroughput)
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// /api/state：根/上一根、全部页的分类、读者、累计统计。
func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	st, err := s.db.Snapshot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, st)
}

// /api/history：每次提交改了哪些键、写了哪些页、释放了哪些页。
func (s *Server) handleHistory(w http.ResponseWriter, _ *http.Request) {
	hist := s.db.History()
	// 最新的排在最前，方便网页直接展示。
	out := make([]kv.CommitInfo, 0, len(hist))
	for i := len(hist) - 1; i >= 0; i-- {
		out = append(out, hist[i])
	}
	writeJSON(w, out)
}

// /api/leaves：每个叶子页的填充率。
func (s *Server) handleLeaves(w http.ResponseWriter, _ *http.Request) {
	leaves, err := s.db.LeafFill()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// 顺带汇总填充率分桶直方图。
	buckets := make([]int, 10) // [0-10%),[10-20%),...,[90-100%]
	for _, l := range leaves {
		b := int(l.FillRatio * 10)
		if b > 9 {
			b = 9
		}
		buckets[b]++
	}
	writeJSON(w, map[string]any{"leaves": leaves, "buckets": buckets})
}

// /api/tree：分层树结构。
func (s *Server) handleTree(w http.ResponseWriter, _ *http.Request) {
	root, err := s.db.Tree()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, root)
}

// /api/locate?key=xxx：键所在叶子和根到叶子的页路径。
func (s *Server) handleLocate(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return
	}
	loc, err := s.db.LocateKey([]byte(key))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, loc)
}

// /api/prefix?prefix=xxx：前缀下的键数（O(树高)，不遍历）。
func (s *Server) handlePrefix(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	// count 和逐键扫描必须在同一个读快照里完成，否则两次 BeginRead 之间
	// 若正好有提交，会得到两个不同版本的结果而假性不一致。
	tx, err := s.db.BeginRead()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer tx.Close()
	n, err := tx.PrefixCount([]byte(prefix))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var manual uint64
	if err := tx.ScanPrefix([]byte(prefix), func(_, _ []byte) bool { manual++; return true }); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"prefix": prefix, "count": n, "scan_count": manual})
}

// /api/throughput?readers=32&ms=300：读吞吐随读者数的曲线。
func (s *Server) handleThroughput(w http.ResponseWriter, r *http.Request) {
	readers := 32
	ms := 300
	if v := r.URL.Query().Get("readers"); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &readers); err != nil || n != 1 {
			readers = 32
		}
	}
	if v := r.URL.Query().Get("ms"); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &ms); err != nil || n != 1 {
			ms = 300
		}
	}
	if readers > 64 {
		readers = 64
	}
	if ms > 2000 {
		ms = 2000
	}
	points, err := s.db.MeasureReadThroughput(readers, time.Duration(ms)*time.Millisecond)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, points)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}
