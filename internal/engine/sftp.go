package engine

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func dialSFTP(ctx context.Context, u *url.URL, opts Options) (*ssh.Client, *sftp.Client, error) {
	addr := u.Host
	if u.Port() == "" {
		addr += ":22"
	}
	var user string
	var pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	var auths []ssh.AuthMethod
	if pass != "" {
		auths = append(auths, ssh.Password(pass))
	}
	keyPath := u.Query().Get("key")
	if keyPath == "" {
		keyPath = opts.Headers["X-SSH-Key"]
	}
	if keyPath != "" {
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, nil, fmt.Errorf("read ssh key: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse ssh key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if len(auths) == 0 {
		return nil, nil, fmt.Errorf("sftp needs password in URL or ?key=/path/to/key")
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auths,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         20 * time.Second,
	}
	sshConn, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, nil, err
	}
	sc, err := sftp.NewClient(sshConn)
	if err != nil {
		_ = sshConn.Close()
		return nil, nil, err
	}
	return sshConn, sc, nil
}

// downloadSFTP 通过 SFTP 下载（单连接 + 断点续传）。
func (e *Engine) downloadSFTP(ctx context.Context, ts *taskState, opts Options) error {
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
	sshConn, sc, err := dialSFTP(ctx, u, opts)
	if err != nil {
		return err
	}
	defer func() { _ = sc.Close(); _ = sshConn.Close() }()

	remotePath := u.Path
	if remotePath == "" || remotePath == "/" {
		return fmt.Errorf("sftp url has no path")
	}
	if name == "" {
		name = path.Base(remotePath)
		if name == "/" || name == "." || name == "" {
			name = "download.bin"
		}
	}
	finalPath := filepath.Join(dir, name)
	partPath := finalPath + ".part"

	fi, statErr := sc.Stat(remotePath)
	var size int64 = -1
	if statErr == nil {
		size = fi.Size()
	}
	ts.mu.Lock()
	ts.task.Name = name
	ts.task.Protocol = string(ProtocolSFTP)
	if size >= 0 {
		ts.task.Total = size
	}
	ts.mu.Unlock()

	fh, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	var offset int64
	if sfi, ferr := fh.Stat(); ferr == nil {
		offset = sfi.Size()
	}
	if size >= 0 && offset > size {
		offset = 0
		_ = fh.Truncate(0)
	}
	ts.mu.Lock()
	ts.done = offset
	ts.mu.Unlock()

	complete := size >= 0 && offset == size && size > 0
	if !complete {
		rf, oerr := sc.Open(remotePath)
		if oerr != nil {
			return oerr
		}
		defer rf.Close()
		if offset > 0 {
			if _, serr := rf.Seek(offset, io.SeekStart); serr != nil {
				return serr
			}
		}
		stop := e.startProgressTicker(ts)
		_, cerr := e.copyToFile(ctx, ts, fh, rf, offset)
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
		return fmt.Errorf("sftp incomplete: got %d want %d", done, total)
	}
	return e.finalizeFile(ts, fh, opts, partPath, finalPath)
}

var _ = strings.Contains
