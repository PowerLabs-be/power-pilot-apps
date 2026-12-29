package access

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

type handler struct{}

func (handler) Command(operator, line string, out io.Writer) uint32 {
	io.WriteString(out, operator+" ran "+line)
	return 3
}

func (handler) Forward(context.Context, string, string, uint32) (io.ReadWriteCloser, error) {
	return nil, errors.New("nothing to open")
}

func newKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func start(t *testing.T, key ssh.PublicKey, change func(*Server)) string {
	t.Helper()
	s := New(newKey(t), []trust.Operator{{Name: "kristof", Key: key}})
	s.Login = 5 * time.Second
	if change != nil {
		change(s)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go s.Listen(l, 2, handler{})
	return l.Addr().String()
}

func login(address string, methods ...ssh.AuthMethod) (*ssh.Client, error) {
	return ssh.Dial("tcp", address, &ssh.ClientConfig{
		User: "x", Auth: methods, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second})
}

func TestLogin(t *testing.T) {
	key := newKey(t)
	address := start(t, key.PublicKey(), nil)
	client, err := login(address, ssh.PublicKeys(key))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	session, _ := client.NewSession()
	out, err := session.Output("status")
	if exit := new(ssh.ExitError); string(out) != "kristof ran status" || !errors.As(err, &exit) || exit.ExitStatus() != 3 {
		t.Errorf("got %q, %v", out, err)
	}

	for name, method := range map[string]ssh.AuthMethod{
		"other key": ssh.PublicKeys(newKey(t)),
		"password":  ssh.Password("admin"),
		"keyboard":  ssh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) { return nil, nil }),
	} {
		if client, err := login(address, method); err == nil {
			client.Close()
			t.Errorf("%s: logged in", name)
		}
	}
	if client, err := login(address); err == nil {
		client.Close()
		t.Error("logged in without anything")
	}
}

func TestNothingElse(t *testing.T) {
	key := newKey(t)
	client, err := login(start(t, key.PublicKey(), nil), ssh.PublicKeys(key))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	session := func() *ssh.Session {
		s, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	shell := session()
	shell.Stdin = strings.NewReader("reboot --yes\n")
	var out strings.Builder
	shell.Stdout = &out
	if err := shell.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := shell.Wait(); err == nil || out.String() != "kristof ran " {
		t.Errorf("a shell: %v, %q", err, out.String())
	}
	if session().RequestPty("xterm", 24, 80, nil) == nil {
		t.Error("gave a terminal")
	}
	if session().RequestSubsystem("sftp") == nil {
		t.Error("gave sftp")
	}
	if session().Setenv("A", "b") == nil {
		t.Error("took a variable")
	}
	if ok, _ := session().SendRequest("auth-agent-req@openssh.com", true, nil); ok {
		t.Error("took the agent")
	}
	if _, err := client.Listen("tcp", "0.0.0.0:0"); err == nil {
		t.Error("listens for the operator")
	}
	if _, _, err := client.OpenChannel("direct-streamlocal@openssh.com", nil); err == nil {
		t.Error("opened a socket")
	}
	if _, err := client.Dial("tcp", "127.0.0.1:22"); err == nil || !strings.Contains(err.Error(), "nothing to open") {
		t.Errorf("forward: %v", err)
	}
}

func TestLimits(t *testing.T) {
	key := newKey(t)
	ended := func(client *ssh.Client) bool {
		done := make(chan struct{})
		go func() { client.Wait(); close(done) }()
		select {
		case <-done:
			return true
		case <-time.After(3 * time.Second):
			return false
		}
	}
	for name, change := range map[string]func(*Server){
		"idle":  func(s *Server) { s.Idle = 100 * time.Millisecond },
		"total": func(s *Server) { s.Total = 100 * time.Millisecond },
	} {
		client, err := login(start(t, key.PublicKey(), change), ssh.PublicKeys(key))
		if err != nil {
			t.Fatal(err)
		}
		if !ended(client) {
			t.Errorf("%s: still connected", name)
		}
	}

	address := start(t, key.PublicKey(), func(s *Server) { s.Login = 300 * time.Millisecond })
	silent, _ := net.Dial("tcp", address)
	silent.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.Copy(io.Discard, silent); err != nil {
		t.Errorf("somebody who says nothing keeps his place: %v", err)
	}

	// Who is logged in takes no place of who still has to
	address = start(t, key.PublicKey(), nil)
	for range 4 {
		client, err := login(address, ssh.PublicKeys(key))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.SendRequest("hello", true, nil) // the answer comes after the place is free
	}
	for range 2 {
		silent, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
	}
	if _, err := login(address, ssh.PublicKeys(key)); err == nil {
		t.Error("more connections than allowed")
	}
}

// hardwareKey signs like a security key, with or without somebody touching it.
type hardwareKey struct {
	private ed25519.PrivateKey
	touched bool
}

func (h hardwareKey) PublicKey() ssh.PublicKey {
	key, err := ssh.ParsePublicKey(ssh.Marshal(struct {
		Type        string
		Key         []byte
		Application string
	}{ssh.KeyAlgoSKED25519, h.private.Public().(ed25519.PublicKey), "ssh:"}))
	if err != nil {
		panic(err)
	}
	return key
}

func (h hardwareKey) Sign(_ io.Reader, data []byte) (*ssh.Signature, error) {
	application, message := sha256.Sum256([]byte("ssh:")), sha256.Sum256(data)
	rest := []byte{0}
	if h.touched {
		rest[0] = 1
	}
	rest = binary.BigEndian.AppendUint32(rest, 5)
	signed := append(append(application[:], rest...), message[:]...)
	return &ssh.Signature{Format: ssh.KeyAlgoSKED25519, Blob: ed25519.Sign(h.private, signed), Rest: rest}, nil
}

func TestHardwareKeyNeedsTouch(t *testing.T) {
	_, private, _ := ed25519.GenerateKey(nil)
	key := hardwareKey{private, true}
	address := start(t, key.PublicKey(), nil)
	client, err := login(address, ssh.PublicKeys(key))
	if err != nil {
		t.Fatalf("touched: %v", err)
	}
	client.Close()
	key.touched = false
	if _, err := login(address, ssh.PublicKeys(key)); err == nil {
		t.Error("logged in without a touch")
	}
}
