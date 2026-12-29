// Package sftptest runs an in-process SSH server with the sftp subsystem, for
// tests that need something to stand in for a Storage Box.
package sftptest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Start runs the server until the test ends. It serves the whole filesystem to
// anyone holding the generated client key, whose private half it writes to
// keyFile. The test chooses where under the filesystem a repository lives.
// Commands are refused, as by a server that only does SFTP.
func Start(t *testing.T) (port int, keyFile string) {
	t.Helper()
	return StartShell(t, nil)
}

// StartShell is Start for a server that also runs commands: each is handed to
// a local shell after shell has had the chance to change it. nil refuses them.
func StartShell(t *testing.T, shell func(command string) string) (port int, keyFile string) {
	t.Helper()
	return start(t, shell, files)
}

func start(t *testing.T, shell func(command string) string, session func(ssh.Channel)) (port int, keyFile string) {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	allowed, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile = filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(k.Marshal(), allowed.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("key not allowed")
		},
	}
	cfg.AddHostKey(hostSigner)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go serve(c, cfg, shell, session)
		}
	}()
	return lis.Addr().(*net.TCPAddr).Port, keyFile
}

// StartSpace is a server with an empty file system in memory that says it has
// this much space. nil does not say.
func StartSpace(t *testing.T, space *sftp.StatVFS) (port int, keyFile string) {
	t.Helper()
	return start(t, nil, func(ch ssh.Channel) {
		h := sftp.InMemHandler()
		h.FileCmd = spaceCmd{h.FileCmd, space}
		srv := sftp.NewRequestServer(ch, h)
		_ = srv.Serve()
		_ = srv.Close()
	})
}

type spaceCmd struct {
	sftp.FileCmder
	space *sftp.StatVFS
}

func (s spaceCmd) StatVFS(*sftp.Request) (*sftp.StatVFS, error) {
	if s.space == nil {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	return s.space, nil
}

// files serves the local disk.
func files(ch ssh.Channel) {
	srv, err := sftp.NewServer(ch)
	if err == nil {
		_ = srv.Serve()
		_ = srv.Close()
	}
}

func serve(c net.Conn, cfg *ssh.ServerConfig, shell func(string) string, session func(ssh.Channel)) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	defer func() { _ = sc.Close() }()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range creqs {
				if req.Type == "exec" && shell != nil && len(req.Payload) > 4 {
					_ = req.Reply(true, nil)
					go runCommand(ch, shell(string(req.Payload[4:])))
					continue
				}
				ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
				_ = req.Reply(ok, nil)
				if ok {
					go func() {
						session(ch)
						_ = ch.Close()
					}()
				}
			}
		}()
	}
}

func runCommand(ch ssh.Channel, command string) {
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
	var status struct{ Code uint32 }
	if err := cmd.Run(); err != nil {
		status.Code = 1
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(status))
	_ = ch.Close()
}
