// Command demo 往 buoykv 里持续写入观测数据，配合 buoyweb 观察页的
// 复制、空闲/待释放变化和读者版本。也用来制造多层树，验证"改一个键
// 复制的页数随树高增长"。
package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand"
	"time"

	"buoykv/cmpkv"
	"buoykv/kv"
)

func main() {
	path := flag.String("path", "buoy.bkv", "数据库文件路径")
	keys := flag.Int("keys", 5000, "键空间大小")
	ops := flag.Int("ops", 100000, "写入操作数")
	sleep := flag.Duration("sleep", 0, "每次操作后的停顿，便于网页观察")
	cmpName := flag.String("comparator", "bytewise", "bytewise | numeric | case-insensitive")
	flag.Parse()

	var cmp cmpkv.Comparator
	switch *cmpName {
	case "numeric":
		cmp = cmpkv.Numeric{}
	case "case-insensitive":
		cmp = cmpkv.CaseInsensitive{}
	default:
		cmp = cmpkv.Bytewise{}
	}
	db, err := kv.Open(*path, kv.Config{Comparator: cmp, NoSync: *sleep > 0})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	rng := rand.New(rand.NewSource(42))
	for i := 0; i < *ops; i++ {
		ki := rng.Intn(*keys)
		key := []byte(fmt.Sprintf("sensor/%04d/temp", ki))
		val := []byte(fmt.Sprintf("%.3f", rng.Float64()*100))
		err := db.Update(func(tx *kv.WriteTx) error {
			if rng.Intn(10) == 0 {
				_, _ = tx.Delete(key)
				return nil
			}
			return tx.Put(key, val)
		})
		if err != nil {
			log.Fatal(err)
		}
		if *sleep > 0 {
			time.Sleep(*sleep)
		}
		if i%2000 == 0 {
			st, _ := db.Snapshot()
			fmt.Printf("op %6d  txid=%d 高度=%d 页数=%d 空闲=%d 待释放=%d 读者=%d\n",
				i, st.CurrentTxid, st.TreeHeight, st.TotalPages,
				st.FreeCount, st.PendingCount, len(st.Readers))
		}
	}
	fmt.Println("demo 写入完成")
}
