package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jlaffaye/ftp"
)

func dialFTP(ctx context.Context, u *url.URL) (*ftp.ServerConn, error) {
	addr := u.Host
	if u.Port() == "" {
		addr += ":21"
	}
	user := "anonymous"
	pass := "anonymous@"
	if u.User != nil {
		user = u.User.Username()
		if p, ok := u.User.Password(); ok {
			pass = p
		}
	}
	opts := []ftp.DialOption{ftp.DialWithTimeout(20 * time.Second), ftp.DialWithContext(ctx)}
	if strings.EqualFold(u.Scheme, "ftps") {
		opts = append(opts, ftp.DialWithExplicitTLS(&tls.Config{ServerName: u.Hostname()}))
	}
	conn, err := ftp.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	if err := conn.Login(user, pass); err != nil {
		_ = conn.Quit()
		return nil, fmt.Errorf("ftp login: %w", err)
	}
	return conn, nil
}

// copyToFile 把 r 从 offset 起顺序写入 fh 并更新进度。
func (e *Engine) copyToFile(ctx context.Context, ts *taskState, fh *os.File, r io.Reader, offset int64) (int64, error) {
	buf := make([]byte, 64*1024)
	pos := offset
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := e.throttle(ctx, ts, int64(n)); err != nil {
				return pos, err
			}
			if _, werr := fh.WriteAt(buf[:n], pos); werr != nil {
				return pos, werr
			}
			pos += int64(n)
			ts.mu.Lock()
			ts.done += int64(n)
			ts.mu.Unlock()
		}
		if rerr == io.EOF {
			return pos, nil
		}
		if rerr != nil {
			return pos, rerr
		}
	}
}

// downloadFTP 通过 FTP/FTPS 下载（单连接 + REST 断点续传）。
func (e *Engine) downloadFTP(ctx context.Context, ts *taskState, opts Options) error {
	ts.mu.Lock()
	rawURL := ts.task.URL
	dir := ts.task.Dir
	name := ts.task.Name
	ts.mu.Unlock()
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	conn, err := dialFTP(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Quit() }()

	remotePath := u.Path
	if remotePath == "" || remotePath == "/" {
		return fmt.Errorf("ftp url has no path")
	}
	if name == "" {
		name = path.Base(remotePath)
		if name == "/" || name == "." || name == "" {
			name = "download.bin"
		}
	}
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"

	size, sizeErr := conn.FileSize(remotePath)
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(DetectProtocol(rawURL))
	if sizeErr == nil && size >= 0 {
		ts.task.Total = size
	}
	ts.mu.Unlock()

	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()

	var offset int64
	if fi, ferr := fh.Stat(); ferr == nil {
		offset = fi.Size()
	}
	if sizeErr == nil && size >= 0 && offset > size {
		offset = 0
		_ = fh.Truncate(0)
	}
	ts.mu.Lock()
	ts.done = offset
	ts.mu.Unlock()

	complete := sizeErr == nil && size >= 0 && offset == size && size > 0
	if !complete {
		stop := e.startProgressTicker(ts)
		var r *ftp.Response
		if offset > 0 {
			r, err = conn.RetrFrom(remotePath, uint64(offset))
			if err != nil {
				// 服务器不支持 REST：退回首部重下
				offset = 0
				ts.mu.Lock()
				ts.done = 0
				ts.mu.Unlock()
				_ = fh.Truncate(0)
				r, err = conn.Retr(remotePath)
			}
		} else {
			r, err = conn.Retr(remotePath)
		}
		if err != nil {
			stop()
			return err
		}
		// ctx 取消时关闭数据流，避免服务器卡住时 Read 永远阻塞
		streamDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = r.Close()
			case <-streamDone:
			}
		}()
		_, cerr := e.copyToFile(ctx, ts, fh, r, offset)
		close(streamDone)
		_ = r.Close()
		stop()
		if cerr != nil {
			return cerr
		}
	}

	ts.mu.Lock()
	if ts.task.Total == 0 {
		ts.task.Total = ts.done
	}
	total := ts.task.Total
	done := ts.done
	ts.mu.Unlock()
	if total > 0 && done != total {
		return fmt.Errorf("ftp incomplete: got %d want %d", done, total)
	}
	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}

var _ = strconv.Itoa
