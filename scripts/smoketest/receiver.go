// Standalone webhook receiver for the end-to-end smoke test.
//   /ok   -> 200, logs the delivery (event id + type + body)
//   /fail -> 500 always, logs the attempt
package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync/atomic"
)

func main() {
	logf, _ := os.Create(os.Getenv("RECEIVER_LOG"))
	defer logf.Close()
	var okCount, failCount int64

	log.SetOutput(io.MultiWriter(os.Stdout, logf))

	http.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := atomic.AddInt64(&okCount, 1)
		log.Printf("OK#%d id=%s type=%s body=%s", n, r.Header.Get("X-Event-Id"), r.Header.Get("X-Event-Type"), string(body))
		w.WriteHeader(200)
		fmt.Fprintln(w, "received")
	})
	http.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&failCount, 1)
		log.Printf("FAIL#%d id=%s type=%s", n, r.Header.Get("X-Event-Id"), r.Header.Get("X-Event-Type"))
		w.WriteHeader(500)
		fmt.Fprintln(w, "boom")
	})
	addr := os.Getenv("RECEIVER_ADDR")
	if addr == "" {
		addr = ":9099"
	}
	log.Printf("receiver listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
