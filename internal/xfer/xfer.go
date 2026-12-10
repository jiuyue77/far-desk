// Package xfer 文件传输引擎：旁路并行连接 + 1MB 分块 + 逐块 CRC32。
//
// 旁路连接由 agent 反向拨号到主控端数据端口，握手为 MAGIC(4) + token(32 ASCII)，
// 之后复用帧协议承载 FileXferChunk 消息（同一 UDP/TCP 五元组之外，与屏幕流隔离）。
package xfer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fardesk/internal/proto"
)

// ChunkSize 单个分块大小
const ChunkSize = 1 << 20

// Magic 数据连接握手标识
var Magic = [4]byte{'F', 'D', 'X', 'F'}

// TokenLen 令牌长度（16 字节 hex 编码为 32 字符）
const TokenLen = 32

const chunkHeader = 18 // id(4) + fileIdx(2) + off(8) + crc(4)

// Role 本端在传输中的角色
type Role int

const (
	// RoleSend 本端发送文件数据
	RoleSend Role = iota
	// RoleReceive 本端接收并落盘
	RoleReceive
)

// Transfer 一次传输会话
type Transfer struct {
	ID      uint32
	Token   string
	Role    Role
	Files   []proto.XferFile
	Streams int

	total    int64
	progress atomic.Int64
	started  time.Time
	connCh   chan proto.FrameConn
	done     chan struct{}
	err      error

	startsMu   sync.Mutex
	starts     []int64
	startsDone chan struct{}
	startsOnce sync.Once
	hasStarts  bool

	cancelCh   chan struct{}
	cancelOnce sync.Once
	connsMu    sync.Mutex
	conns      []proto.FrameConn

	rateKBps   atomic.Int64
	rateMu     sync.Mutex
	rateTokens float64
	rateLast   time.Time
}

// NewToken 生成随机传输令牌
func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// New 创建传输并立即等待数据连接
func New(id uint32, token string, role Role, files []proto.XferFile, streams int) *Transfer {
	if streams < 1 {
		streams = 1
	}
	return NewWithChan(id, token, role, files, streams, make(chan proto.FrameConn, streams))
}

// NewWithChan 用外部令牌通道创建传输（主控端先注册令牌，避免 agent 拨号过快丢连接）
func NewWithChan(id uint32, token string, role Role, files []proto.XferFile, streams int, connCh chan proto.FrameConn) *Transfer {
	if streams < 1 {
		streams = 1
	}
	t := &Transfer{
		ID:         id,
		Token:      token,
		Role:       role,
		Files:      files,
		Streams:    streams,
		started:    time.Now(),
		connCh:     connCh,
		done:       make(chan struct{}),
		starts:     make([]int64, len(files)),
		startsDone: make(chan struct{}),
		cancelCh:   make(chan struct{}),
	}
	for _, f := range files {
		t.total += f.Size
	}
	go t.run()
	return t
}

// SetStarts 设置断点续传偏移（长度不足部分按 0 处理），并同步进度起点。
func (t *Transfer) SetStarts(starts []int64) {
	t.startsMu.Lock()
	var sum int64
	for i := range t.starts {
		var v int64
		if i < len(starts) {
			v = starts[i]
		}
		if v < 0 || v > t.Files[i].Size {
			v = 0
		}
		t.starts[i] = v
		sum += v
	}
	t.hasStarts = true
	t.startsMu.Unlock()
	t.progress.Store(sum)
	t.startsOnce.Do(func() { close(t.startsDone) })
}

// HasStarts 是否已设置续传偏移。
func (t *Transfer) HasStarts() bool {
	t.startsMu.Lock()
	defer t.startsMu.Unlock()
	return t.hasStarts
}

func (t *Transfer) startOf(idx int) int64 {
	t.startsMu.Lock()
	defer t.startsMu.Unlock()
	if idx < 0 || idx >= len(t.starts) {
		return 0
	}
	return t.starts[idx]
}

// ExistingStarts 扫描接收端已有文件大小，生成续传偏移（用于接收方回传发送方）。
func ExistingStarts(files []proto.XferFile) []int64 {
	out := make([]int64, len(files))
	for i, f := range files {
		if f.Skip {
			continue
		}
		st, err := os.Stat(f.Target)
		if err != nil || st.IsDir() {
			continue
		}
		n := st.Size()
		if n < 0 || n > f.Size {
			n = 0
		}
		out[i] = n
	}
	return out
}

// Attach 挂入一条已握手的数据连接
func (t *Transfer) Attach(c proto.FrameConn) {
	select {
	case t.connCh <- c:
	default:
		_ = c.Close()
	}
}

// Done 传输结束信号
func (t *Transfer) Done() <-chan struct{} { return t.done }

// SetRateLimit 设置发送方向限速（KB/s），0 表示不限速；传输过程中可随时调整。
func (t *Transfer) SetRateLimit(kbps int) {
	if kbps < 0 {
		kbps = 0
	}
	t.rateKBps.Store(int64(kbps))
}

// throttle 按令牌桶限制多路并发发送的合计速率；取消时能及时退出等待。
func (t *Transfer) throttle(n int) {
	rate := t.rateKBps.Load()
	if rate <= 0 || n <= 0 {
		return
	}
	perSec := float64(rate) * 1024
	t.rateMu.Lock()
	now := time.Now()
	if t.rateLast.IsZero() {
		t.rateLast = now
	}
	t.rateTokens += now.Sub(t.rateLast).Seconds() * perSec
	if t.rateTokens > perSec {
		t.rateTokens = perSec
	}
	t.rateLast = now
	t.rateTokens -= float64(n)
	wait := time.Duration(0)
	if t.rateTokens < 0 {
		wait = time.Duration(-t.rateTokens / perSec * float64(time.Second))
		t.rateTokens = 0
	}
	t.rateMu.Unlock()
	for wait > 0 {
		step := wait
		if step > 100*time.Millisecond {
			step = 100 * time.Millisecond
		}
		select {
		case <-t.cancelCh:
			return
		case <-time.After(step):
		}
		wait -= step
	}
}

// Wait 阻塞到传输结束
func (t *Transfer) Wait() error {
	<-t.done
	return t.err
}

// Err 传输错误（仅在 Done 关闭后有效）
func (t *Transfer) Err() error { return t.err }

// Progress 已传输字节
func (t *Transfer) Progress() int64 { return t.progress.Load() }

// Total 总字节
func (t *Transfer) Total() int64 { return t.total }

// Elapsed 已耗时
func (t *Transfer) Elapsed() time.Duration { return time.Since(t.started) }

// SpeedMBps 平均速度（MB/s）
func (t *Transfer) SpeedMBps() float64 {
	sec := t.Elapsed().Seconds()
	if sec <= 0 {
		return 0
	}
	return float64(t.progress.Load()) / sec / (1 << 20)
}

func (t *Transfer) finish(err error) {
	t.err = err
	close(t.done)
}

func (t *Transfer) run() {
	conns := make([]proto.FrameConn, 0, t.Streams)
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for len(conns) < t.Streams {
		select {
		case c := <-t.connCh:
			conns = append(conns, c)
			t.connsMu.Lock()
			t.conns = append(t.conns, c)
			t.connsMu.Unlock()
		case <-t.cancelCh:
			t.closeConns(conns)
			t.finish(errCanceled)
			return
		case <-timeout.C:
			t.closeConns(conns)
			t.finish(fmt.Errorf("等待数据连接超时（%d/%d）", len(conns), t.Streams))
			return
		}
	}
	var err error
	if t.Role == RoleSend {
		// 等待接收方回传续传偏移；未收到则按整文件传输。
		select {
		case <-t.startsDone:
		case <-time.After(2 * time.Second):
		}
		err = t.send(conns)
	} else {
		err = t.receive(conns)
	}
	t.closeConns(conns)
	t.finish(err)
}

// errCanceled 传输被本端取消
var errCanceled = errors.New("传输已取消")

// Cancel 中止传输：关闭数据连接，收发循环随即退出。
func (t *Transfer) Cancel() {
	t.cancelOnce.Do(func() { close(t.cancelCh) })
	t.connsMu.Lock()
	conns := t.conns
	t.connsMu.Unlock()
	t.closeConns(conns)
}

func (t *Transfer) closeConns(conns []proto.FrameConn) {
	for _, c := range conns {
		_ = c.Close()
	}
}

type chunkJob struct {
	idx  int
	off  int64
	data []byte
}

// send 顺序读文件、分块后交给多个连接并行发送
func (t *Transfer) send(conns []proto.FrameConn) error {
	jobs := make(chan chunkJob, len(conns)*4)
	errCh := make(chan error, len(conns))
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c proto.FrameConn) {
			defer wg.Done()
			for j := range jobs {
				payload := encodeChunk(t.ID, j.idx, j.off, j.data)
				f := &proto.Frame{Chan: proto.ChanFile, Type: proto.FileMsgXferChunk, Payload: payload}
				if err := c.WriteFrame(f); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				t.progress.Add(int64(len(j.data)))
				t.throttle(len(j.data))
			}
		}(c)
	}
	perr := t.produce(jobs, errCh)
	close(jobs)
	wg.Wait()
	select {
	case werr := <-errCh:
		if perr == nil {
			perr = werr
		}
	default:
	}
	return perr
}

func (t *Transfer) produce(jobs chan<- chunkJob, errCh <-chan error) error {
	buf := make([]byte, ChunkSize)
	for idx, f := range t.Files {
		if f.Dir || f.Skip {
			continue
		}
		fh, err := os.Open(f.Source)
		if err != nil {
			return fmt.Errorf("打开 %s 失败: %w", f.Source, err)
		}
		off := t.startOf(idx)
		if off > 0 {
			if _, err := fh.Seek(off, io.SeekStart); err != nil {
				fh.Close()
				return fmt.Errorf("定位 %s 失败: %w", f.Source, err)
			}
		}
		for {
			n, rerr := io.ReadFull(fh, buf)
			if n > 0 {
				data := make([]byte, n)
				copy(data, buf[:n])
				select {
				case jobs <- chunkJob{idx: idx, off: off, data: data}:
				case werr := <-errCh:
					fh.Close()
					return werr
				case <-t.cancelCh:
					fh.Close()
					return errCanceled
				}
				off += int64(n)
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			if rerr != nil {
				fh.Close()
				return fmt.Errorf("读取 %s 失败: %w", f.Source, rerr)
			}
		}
		fh.Close()
	}
	return nil
}

// receive 并行接收分块，按偏移落盘，结束时校验文件大小
func (t *Transfer) receive(conns []proto.FrameConn) error {
	// 断点续传：保留已有部分，按实际大小继续写入（超出目标的残留文件先清零）。
	if !t.HasStarts() {
		t.SetStarts(ExistingStarts(t.Files))
	}
	files := make([]*os.File, len(t.Files))
	for i, f := range t.Files {
		if err := os.MkdirAll(filepath.Dir(f.Target), 0o755); err != nil {
			t.closeFiles(files)
			return fmt.Errorf("创建目录失败: %w", err)
		}
		if f.Dir {
			if err := os.MkdirAll(f.Target, 0o755); err != nil {
				t.closeFiles(files)
				return fmt.Errorf("创建目录 %s 失败: %w", f.Target, err)
			}
			continue
		}
		if f.Skip {
			continue
		}
		if st, err := os.Stat(f.Target); err == nil && st.Size() > f.Size {
			_ = os.Truncate(f.Target, 0)
		}
		fh, err := os.OpenFile(f.Target, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.closeFiles(files)
			return fmt.Errorf("创建文件 %s 失败: %w", f.Target, err)
		}
		files[i] = fh
	}

	var mu sync.Mutex
	errCh := make(chan error, len(conns))
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c proto.FrameConn) {
			defer wg.Done()
			for {
				fr, err := c.ReadFrame()
				if err != nil {
					if err == io.EOF || err == io.ErrUnexpectedEOF {
						return
					}
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if fr.Chan != proto.ChanFile || fr.Type != proto.FileMsgXferChunk {
					continue
				}
				id, idx, off, sum, data, err := decodeChunk(fr.Payload)
				if err != nil || id != t.ID {
					continue
				}
				if idx >= len(files) || files[idx] == nil {
					continue
				}
				if crc32.ChecksumIEEE(data) != sum {
					select {
					case errCh <- fmt.Errorf("分块校验失败: file=%s off=%d", t.Files[idx].Target, off):
					default:
					}
					return
				}
				if off < 0 || off+int64(len(data)) > t.Files[idx].Size {
					select {
					case errCh <- fmt.Errorf("分块偏移越界: file=%s off=%d len=%d", t.Files[idx].Target, off, len(data)):
					default:
					}
					return
				}
				mu.Lock()
				_, werr := files[idx].WriteAt(data, off)
				mu.Unlock()
				if werr != nil {
					select {
					case errCh <- werr:
					default:
					}
					return
				}
				t.progress.Add(int64(len(data)))
			}
		}(c)
	}
	wg.Wait()
	t.closeFiles(files)

	select {
	case err := <-errCh:
		return err
	default:
	}
	for _, f := range t.Files {
		if f.Dir || f.Skip {
			continue
		}
		st, err := os.Stat(f.Target)
		if err != nil {
			return fmt.Errorf("校验 %s 失败: %w", f.Target, err)
		}
		if st.Size() != f.Size {
			return fmt.Errorf("文件大小不一致: %s 期望 %d 实际 %d", f.Target, f.Size, st.Size())
		}
		if f.SHA256 == "" {
			continue
		}
		sum, err := fileSHA256(f.Target)
		if err != nil {
			return fmt.Errorf("计算 %s 摘要失败: %w", f.Target, err)
		}
		if sum != f.SHA256 {
			return fmt.Errorf("SHA256 校验失败: %s", f.Target)
		}
	}
	return nil
}

// fileSHA256 计算文件 SHA256（hex）。
func fileSHA256(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (t *Transfer) closeFiles(files []*os.File) {
	for _, fh := range files {
		if fh != nil {
			_ = fh.Close()
		}
	}
}

func encodeChunk(id uint32, idx int, off int64, data []byte) []byte {
	payload := make([]byte, chunkHeader+len(data))
	binary.BigEndian.PutUint32(payload[0:4], id)
	binary.BigEndian.PutUint16(payload[4:6], uint16(idx))
	binary.BigEndian.PutUint64(payload[6:14], uint64(off))
	binary.BigEndian.PutUint32(payload[14:18], crc32.ChecksumIEEE(data))
	copy(payload[chunkHeader:], data)
	return payload
}

func decodeChunk(p []byte) (id uint32, idx int, off int64, sum uint32, data []byte, err error) {
	if len(p) < chunkHeader {
		err = fmt.Errorf("分块头长度不足: %d", len(p))
		return
	}
	id = binary.BigEndian.Uint32(p[0:4])
	idx = int(binary.BigEndian.Uint16(p[4:6]))
	off = int64(binary.BigEndian.Uint64(p[6:14]))
	sum = binary.BigEndian.Uint32(p[14:18])
	data = p[chunkHeader:]
	return
}

// newXferFile 构造传输文件项，并预计算源文件 SHA256 供接收方终校验。
func newXferFile(source, target string, size int64) (proto.XferFile, error) {
	sum, err := fileSHA256(source)
	if err != nil {
		return proto.XferFile{}, fmt.Errorf("读取 %s 失败: %w", source, err)
	}
	return proto.XferFile{Source: source, Target: target, Size: size, SHA256: sum}, nil
}

// Expand 把本地路径（文件/目录）展开为传输文件列表；目录递归，目录本身也作为目录项下发，
// 接收方据此保留空目录。targetDir 为接收方根目录，保留源目录名与内部相对结构；
// 多个源同名时自动追加序号，避免互相覆盖；符号链接（含 junction）跳过，防止循环与越界。
func Expand(sources []string, targetDir string) ([]proto.XferFile, error) {
	out := make([]proto.XferFile, 0, len(sources))
	used := make(map[string]bool, len(sources))
	for _, src := range sources {
		src = filepath.Clean(src)
		info, err := os.Stat(src)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 失败: %w", src, err)
		}
		name := uniqueName(used, filepath.Base(src))
		if !info.IsDir() {
			xf, err := newXferFile(src, filepath.Join(targetDir, name), info.Size())
			if err != nil {
				return nil, err
			}
			out = append(out, xf)
			continue
		}
		root := filepath.Join(targetDir, name)
		out = append(out, proto.XferFile{Source: src, Target: root, Dir: true})
		err = filepath.Walk(src, func(p string, fi os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			if rel == "." || fi.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if fi.IsDir() {
				out = append(out, proto.XferFile{Source: p, Target: filepath.Join(root, rel), Dir: true})
				return nil
			}
			xf, err := newXferFile(p, filepath.Join(root, rel), fi.Size())
			if err != nil {
				return err
			}
			out = append(out, xf)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// uniqueName 返回 used 中未占用的名称，重复时追加 “ (n)”。
func uniqueName(used map[string]bool, base string) string {
	name := base
	for n := 1; used[name]; n++ {
		name = fmt.Sprintf("%s (%d)", base, n)
	}
	used[name] = true
	return name
}

// Measure 统计待传输内容：文件数与总字节（目录不计），用于传输前的限额判断。
func Measure(sources []string) (int, int64, error) {
	var count int
	var total int64
	for _, src := range sources {
		src = filepath.Clean(src)
		info, err := os.Stat(src)
		if err != nil {
			return 0, 0, fmt.Errorf("读取 %s 失败: %w", src, err)
		}
		if !info.IsDir() {
			count++
			total += info.Size()
			continue
		}
		err = filepath.Walk(src, func(p string, fi os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
				return nil
			}
			count++
			total += fi.Size()
			return nil
		})
		if err != nil {
			return 0, 0, err
		}
	}
	return count, total, nil
}

// TopLevelPaths 返回清单在 root 下的顶层项（按出现顺序去重）。
// 剪贴板只写入顶层项，粘贴时由资源管理器递归展开目录。
func TopLevelPaths(files []proto.XferFile, root string) []string {
	seen := make(map[string]bool, 1)
	out := make([]string, 0, 1)
	for _, f := range files {
		rel, err := filepath.Rel(root, f.Target)
		if err != nil || rel == "." || rel == "" {
			continue
		}
		if i := strings.IndexRune(rel, filepath.Separator); i >= 0 {
			rel = rel[:i]
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, filepath.Join(root, rel))
	}
	return out
}

// ClipboardStagingBase 剪贴板暂存根目录（主控端与 agent 共同约定）。
func ClipboardStagingBase() string {
	return filepath.Join(os.TempDir(), "FarDesk", "clipboard")
}

// CleanupStaging 删除暂存根目录下超过保留期的任务目录。
func CleanupStaging(keep time.Duration) {
	base := ClipboardStagingBase()
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < keep {
			continue
		}
		_ = os.RemoveAll(filepath.Join(base, e.Name()))
	}
}
