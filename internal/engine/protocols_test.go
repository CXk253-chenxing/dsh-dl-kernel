package engine

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// ---- 最小 FTP 测试服务器 ----

func startFTPServer(t *testing.T, files map[string][]byte) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFTPConn(c, files)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func serveFTPConn(c net.Conn, files map[string][]byte) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprintf(c, "220 test ftp\r\n")
	var rest int64
	var pasv net.Listener
	defer func() {
		if pasv != nil {
			_ = pasv.Close()
		}
	}()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 2)
		cmd := strings.ToUpper(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = parts[1]
		}
		switch cmd {
		case "USER":
			fmt.Fprintf(c, "331 need pass\r\n")
		case "PASS":
			fmt.Fprintf(c, "230 ok\r\n")
		case "FEAT":
			fmt.Fprintf(c, "211-Features:\r\n211 End\r\n")
		case "TYPE", "OPTS", "PWD", "CWD":
			fmt.Fprintf(c, "200 ok\r\n")
		case "PASV":
			if pasv != nil {
				_ = pasv.Close()
			}
			l, lerr := net.Listen("tcp", "127.0.0.1:0")
			if lerr != nil {
				fmt.Fprintf(c, "425 fail\r\n")
				continue
			}
			pasv = l
			port := l.Addr().(*net.TCPAddr).Port
			fmt.Fprintf(c, "227 Entering Passive Mode (127,0,0,1,%d,%d)\r\n", port>>8, port&255)
		case "REST":
			rest, _ = strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
			fmt.Fprintf(c, "350 restarting at %d\r\n", rest)
		case "SIZE":
			data, ok := files[arg]
			if !ok {
				fmt.Fprintf(c, "550 no such file\r\n")
				continue
			}
			fmt.Fprintf(c, "213 %d\r\n", len(data))
		case "RETR":
			data, ok := files[arg]
			if !ok {
				fmt.Fprintf(c, "550 no such file\r\n")
				continue
			}
			if pasv == nil {
				fmt.Fprintf(c, "425 use PASV\r\n")
				continue
			}
			off := rest
			rest = 0
			if off > int64(len(data)) {
				off = int64(len(data))
			}
			fmt.Fprintf(c, "150 opening data\r\n")
			dc, derr := pasv.Accept()
			if derr == nil {
				_, _ = dc.Write(data[off:])
				_ = dc.Close()
			}
			_ = pasv.Close()
			pasv = nil
			fmt.Fprintf(c, "226 transfer complete\r\n")
		case "QUIT":
			fmt.Fprintf(c, "221 bye\r\n")
			return
		default:
			fmt.Fprintf(c, "502 not implemented\r\n")
		}
	}
}

func TestFTPDownload(t *testing.T) {
	payload := makePayload(300 << 10)
	addr, stop := startFTPServer(t, map[string][]byte{"/blob.bin": payload})
	defer stop()
	dir := t.TempDir()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add("ftp://user:pass@"+addr+"/blob.bin", Options{Dir: dir, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("ftp content mismatch")
	}
}

// ---- 最小 SSH/SFTP 测试服务器 ----

func startSFTPServer(t *testing.T, user, pass string) (string, func()) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(pw) == pass {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					_ = c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "only session")
						continue
					}
					ch, requests, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range requests {
							if req.Type == "subsystem" {
								_ = req.Reply(true, nil)
								srv, serr := sftp.NewServer(ch)
								if serr == nil {
									_ = srv.Serve()
									_ = srv.Close()
								}
								return
							}
							_ = req.Reply(false, nil)
						}
					}()
				}
				_ = sc.Close()
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestSFTPDownload(t *testing.T) {
	dir := t.TempDir()
	payload := makePayload(200 << 10)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "blob.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	addr, stop := startSFTPServer(t, "u", "p")
	defer stop()
	eng := New(t.TempDir(), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := eng.Add("sftp://u:p@"+addr+src, Options{Dir: dir, Connections: 1})
	if err != nil {
		t.Fatal(err)
	}
	done, err := eng.Wait(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status=%s err=%s", done.Status, done.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, done.Name))
	if shaOf(got) != shaOf(payload) {
		t.Fatal("sftp content mismatch")
	}
}
