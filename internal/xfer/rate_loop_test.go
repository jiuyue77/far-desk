package xfer

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fardesk/internal/proto"
	"fardesk/internal/transport"
)

// TestSharedLimiterLoopback 真实 TCP 环回 + 真实文件验证：两路并发传输共享同一限速器，
// 合计吞吐应接近设置值（4MB / 2MBps ≈ 2s），而不是两路各自满速（≈1s）。
// 这是 0.9.3 修复「并发等待导致限速翻倍」的回归用例。
func TestSharedLimiterLoopback(t *testing.T) {
	const (
		size   = 2 << 20
		limit  = 2048 // KB/s
		chunks = 2
	)
	dir := t.TempDir()
	files := make([][]proto.XferFile, chunks)
	for i := 0; i < chunks; i++ {
		src := filepath.Join(dir, "src"+string(rune('a'+i))+".bin")
		if err := os.WriteFile(src, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = []proto.XferFile{{
			Source: src,
			Target: filepath.Join(dir, "dst"+string(rune('a'+i))+".bin"),
			Size:   size,
		}}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var recvWG sync.WaitGroup
	counts := make(chan int64, chunks)
	for i := 0; i < chunks; i++ {
		recvWG.Add(1)
		go func() {
			defer recvWG.Done()
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer c.Close()
			fc := transport.WrapTCP(c)
			var n int64
			for {
				fr, rerr := fc.ReadFrame()
				if rerr != nil {
					break
				}
				if fr.Chan == proto.ChanFile && fr.Type == proto.FileMsgXferChunk && len(fr.Payload) > chunkHeader {
					n += int64(len(fr.Payload) - chunkHeader)
				}
			}
			counts <- n
		}()
	}

	lim := NewLimiter(limit)
	start := time.Now()
	var sendWG sync.WaitGroup
	for i := 0; i < chunks; i++ {
		tf := NewWithChan(uint32(i+1), "tok", RoleSend, files[i], 1, make(chan proto.FrameConn, 1))
		tf.SetLimiter(lim)
		tf.SetStarts([]int64{0})
		sendWG.Add(1)
		go func(tf *Transfer) {
			defer sendWG.Done()
			c, derr := net.Dial("tcp", ln.Addr().String())
			if derr != nil {
				t.Error(derr)
				return
			}
			tf.Attach(transport.WrapTCP(c))
			if werr := tf.Wait(); werr != nil {
				t.Errorf("传输失败: %v", werr)
			}
		}(tf)
	}
	sendWG.Wait()
	recvWG.Wait()
	close(counts)
	elapsed := time.Since(start)

	var total int64
	for n := range counts {
		total += n
	}
	if total != int64(size*chunks) {
		t.Fatalf("接收字节 %d，期望 %d", total, size*chunks)
	}
	// 若两路各用独立限速，4MB 在 2MB/s 下约 1s；共享限速应接近 2s。
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("共享限速未生效，耗时仅 %v", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("限速明显偏慢或阻塞，耗时 %v", elapsed)
	}
	t.Logf("两路并发 4MB，限速 %d KB/s，实际耗时 %v", limit, elapsed.Truncate(time.Millisecond))
}
