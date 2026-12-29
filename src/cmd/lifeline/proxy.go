package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/coder/websocket"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
)

func dialService(ctx context.Context, url string) (net.Conn, *websocket.Conn, error) {
	if url == "" {
		return nil, nil, errors.New("run lifeline setup first")
	}
	ws, _, err := websocket.Dial(ctx, url+"/v1/operator", &websocket.DialOptions{
		HTTPClient: &http.Client{Timeout: 30 * time.Second}, // to connect, not for the connection
	})
	if err != nil {
		return nil, nil, fmt.Errorf("can't reach the service: %w", err)
	}
	return websocket.NetConn(ctx, ws, websocket.MessageBinary), ws, nil
}

// proxy connects ssh to the service. ssh starts it, as its ProxyCommand. Next to
// the bytes for ssh the service sends news for the person who waits.
func proxy(ctx context.Context, url string) error {
	conn, ws, err := dialService(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		io.Copy(conn, os.Stdin)
		conn.Close()
	}()
	for {
		kind, data, err := ws.Read(ctx)
		switch {
		case websocket.CloseStatus(err) == websocket.StatusNormalClosure || errors.Is(err, net.ErrClosed):
			return nil
		case err != nil:
			return err
		case kind == websocket.MessageBinary:
			if _, err := os.Stdout.Write(data); err != nil {
				return nil // ssh is done
			}
		default:
			var news message.Waiting
			if json.Unmarshal(data, &news) == nil {
				fmt.Fprintln(os.Stderr, tell(news))
			}
		}
	}
}

func tell(news message.Waiting) string {
	switch {
	case news.Connected:
		return "Connected. If your key has a button, touch it now."
	case news.NextCall < -5*60:
		return "The device is late, it may have no power or internet. Waiting for it, 30 minutes at most."
	case news.NextCall < 60:
		return "The device calls again within a minute."
	}
	return fmt.Sprintf("The device calls again within %d minutes.", (news.NextCall+59)/60)
}
