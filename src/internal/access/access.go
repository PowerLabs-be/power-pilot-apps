// Package access is an SSH server that can do very little: log in an operator
// with a key, run one command of a fixed list, and forward to a few names. The
// app and the service both use it. There is no shell, password or subsystem, and
// no code here that could be switched on by mistake.
package access

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

// Handler does the work for an operator who logged in.
type Handler interface {
	// Command returns the exit code. It has to finish by itself: the connection
	// can be gone long before.
	Command(operator, line string, out io.Writer) uint32
	// Forward opens what the operator asked for. The context ends with the
	// connection.
	Forward(ctx context.Context, operator, host string, port uint32) (io.ReadWriteCloser, error)
}

// Server has the limits of every connection. Zero is no limit.
type Server struct {
	Open  func() bool   // whether somebody may log in now, nil is always
	Login time.Duration // to log in
	Idle  time.Duration // without a byte of a command or a forward
	Total time.Duration

	config *ssh.ServerConfig
}

// New makes a server that only knows these operators.
func New(hostKey ssh.Signer, operators []trust.Operator) *Server {
	config := &ssh.ServerConfig{
		ServerVersion:           "SSH-2.0-Lifeline",
		MaxAuthTries:            3,
		PublicKeyAuthAlgorithms: trust.KeyTypes,
		// The signature is checked after this. For hardware keys that includes
		// that somebody touched it, as nothing here says it may be left out.
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			for _, o := range operators {
				if bytes.Equal(o.Key.Marshal(), key.Marshal()) {
					return &ssh.Permissions{Extensions: map[string]string{"operator": o.Name}}, nil
				}
			}
			return nil, errors.New("unknown key")
		},
	}
	config.AddHostKey(hostKey)
	return &Server{config: config}
}

// Listen lets at most max connections log in at the same time and refuses the
// rest. Who is logged in does not count anymore.
func (s *Server) Listen(l net.Listener, max int, h Handler) error {
	slots := make(chan struct{}, max)
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			log.Printf("ssh: %v", err)
			time.Sleep(time.Second)
			continue
		}
		select {
		case slots <- struct{}{}:
			go func() {
				free := sync.OnceFunc(func() { <-slots })
				defer free()
				s.Serve(context.Background(), conn, h, free)
			}()
		default:
			conn.Close()
		}
	}
}

// Serve handles one connection until it ends. It calls loggedIn when it knows that
// this is an operator.
func (s *Server) Serve(ctx context.Context, conn net.Conn, h Handler, loggedIn func()) {
	defer conn.Close()
	if s.Open != nil && !s.Open() {
		return
	}
	conn.SetDeadline(time.Now().Add(s.Login))
	client, channels, requests, err := ssh.NewServerConn(conn, s.config)
	if err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	loggedIn()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { client.Close() })()
	if s.Total > 0 {
		defer time.AfterFunc(s.Total, cancel).Stop()
	}
	active := func() {}
	if s.Idle > 0 {
		idle := time.AfterFunc(s.Idle, cancel)
		defer idle.Stop()
		active = func() { idle.Reset(s.Idle) }
	}

	// Answers no to everything, like listening on a port here
	go ssh.DiscardRequests(requests)

	operator := client.Permissions.Extensions["operator"]
	for channel := range channels {
		switch channel.ChannelType() {
		case "session":
			go session(channel, active, func(line string, out io.Writer) uint32 {
				return h.Command(operator, line, out)
			})
		case "direct-tcpip":
			go forward(ctx, channel, active, func(host string, port uint32) (io.ReadWriteCloser, error) {
				return h.Forward(ctx, operator, host, port)
			})
		default:
			channel.Reject(ssh.UnknownChannelType, "not available")
		}
	}
}

func session(request ssh.NewChannel, active func(), run func(line string, out io.Writer) uint32) {
	channel, requests, err := request.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	for r := range requests {
		var exec struct{ Line string }
		// Who asks for a shell gets the answer to an empty command
		if r.Type != "shell" && (r.Type != "exec" || ssh.Unmarshal(r.Payload, &exec) != nil) {
			r.Reply(false, nil)
			continue
		}
		r.Reply(true, nil)
		go ssh.DiscardRequests(requests)
		code := run(exec.Line, activeStream{channel, active})
		channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
		return
	}
}

func forward(ctx context.Context, request ssh.NewChannel, active func(), open func(string, uint32) (io.ReadWriteCloser, error)) {
	var to struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(request.ExtraData(), &to); err != nil {
		request.Reject(ssh.ConnectionFailed, "damaged request")
		return
	}
	peer, err := open(to.Host, to.Port)
	if err != nil {
		request.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	defer peer.Close()
	defer context.AfterFunc(ctx, func() { peer.Close() })()
	channel, requests, err := request.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	go ssh.DiscardRequests(requests)
	join(activeStream{channel, active}, peer)
}

// activeStream postpones the idle limit with every byte.
type activeStream struct {
	ssh.Channel
	active func()
}

func (a activeStream) Read(p []byte) (int, error) {
	n, err := a.Channel.Read(p)
	a.active()
	return n, err
}

func (a activeStream) Write(p []byte) (int, error) {
	a.active()
	return a.Channel.Write(p)
}

// join copies both ways until both ends are done.
func join(a, b io.ReadWriteCloser) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(a, b)
		closeWrite(a)
	}()
	io.Copy(b, a)
	closeWrite(b)
	<-done
}

// closeWrite says that no more comes, but still lets the other end finish. A
// stream that can't do that is closed.
func closeWrite(s io.Closer) {
	if half, ok := s.(interface{ CloseWrite() error }); ok {
		half.CloseWrite()
		return
	}
	s.Close()
}
