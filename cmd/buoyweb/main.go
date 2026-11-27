// Command buoyweb 启动 buoykv 文件内部检视器网页。
//
// 用法：
//
//	buoyweb -path data.bkv -addr :8080
//
// 文件不存在时会自动建库。可配合 cmd/demo 一边写入一边在网页观察
// 复制页数、空闲/待释放页和读者版本的变化。
package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"time"

	"buoykv/cmpkv"
	"buoykv/kv"
	"buoykv/web"
)

func main() {
	path := flag.String("path", "buoy.bkv", "数据库文件路径")
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	cmpName := flag.String("comparator", "bytewise", "比较器: bytewise | numeric | case-insensitive")
	noSync := flag.Bool("nosync", false, "跳过 fsync（仅演示用）")
	// demo-writer 在本进程内持续写入，让提交历史、复制页数、空闲/待
	// 释放页和读者版本都能在网页上实时观察到（提交历史是内存环形缓冲，
	// 必须由持有数据库句柄的同一进程产生才可见）。
	demoWriter := flag.Bool("demo-writer", false, "在进程内启动一个持续写入的演示协程")
	demoInterval := flag.Duration("demo-interval", 20*time.Millisecond, "演示写入间隔")
	flag.Parse()

	var cmp cmpkv.Comparator
	switch *cmpName {
	case "bytewise", "":
		cmp = cmpkv.Bytewise{}
	case "numeric":
		cmp = cmpkv.Numeric{}
	case "case-insensitive":
		cmp = cmpkv.CaseInsensitive{}
	default:
		log.Fatalf("unknown comparator %q", *cmpName)
	}

	db, err := kv.Open(*path, kv.Config{Comparator: cmp, NoSync: *noSync})
	if err != nil {
		log.Fatalf("open %s: %v", *path, err)
	}
	defer db.Close()

	if *demoWriter {
		go runDemoWriter(db, *demoInterval)
	}

	srv := web.New(db)
	fmt.Printf("buoykv 检视器已启动: http://localhost%s  (文件 %s, 比较器 %s)\n",
		*addr, *path, cmp.Name())
	log.Fatal(http.ListenAndServe(*addr, srv.Handler()))
}

// runDemoWriter 在同一进程里持续做随机写/删，让网页能看到实时的
// 提交历史和页状态变化。
func runDemoWriter(db *kv.DB, interval time.Duration) {
	rng := rand.New(rand.NewSource(7))
	i := 0
	for {
		ki := rng.Intn(2000)
		key := []byte(fmt.Sprintf("sensor/%04d/temp", ki))
		err := db.Update(func(tx *kv.WriteTx) error {
			if rng.Intn(10) == 0 {
				_, _ = tx.Delete(key)
				return nil
			}
			return tx.Put(key, []byte(fmt.Sprintf("%.3f", rng.Float64()*100)))
		})
		if err != nil {
			log.Printf("demo write: %v", err)
			return
		}
		i++
		time.Sleep(interval)
	}
}
