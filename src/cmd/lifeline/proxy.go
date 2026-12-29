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

// dialService tries all addresses, the main one first. The devices do that too.
func dialService(ctx context.Context, urls []string) (net.Conn, *websocket.Conn, error) {
	err := errors.New("run lifeline setup first")
	for i, url := range urls {
		var ws *websocket.Conn
		ws, _, err = websocket.Dial(ctx, url+"/v1/operator", &websocket.DialOptions{
			HTTPClient: &http.Client{Timeout: 15 * time.Second}, // to connect, not for the connection
		})
		if err == nil {
			return websocket.NetConn(ctx, ws, websocket.MessageBinary), ws, nil
		}
		err = fmt.Errorf("can't reach the service: %w", err)
		if i < len(urls)-1 {
			fmt.Fprintf(os.Stderr, "%v\nTrying %s.\n", err, urls[i+1])
		}
	}
	return nil, nil, err
}

// proxy connects ssh to the service. ssh starts it, as its ProxyCommand. Next to
// the bytes for ssh the service sends news for the person who waits.
func proxy(ctx context.Context, urls []string) error {
	conn, ws, err := dialService(ctx, urls)
	if err != nil {
		return err
	}
	defer conn.Close()
	ws.SetReadLimit(1 << 20) // the largest packet of SSH is 256 KB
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
		return "\aConnected. Log in within 2 minutes: ssh can ask for a PIN or passphrase, and your key for a touch."
	case news.NextCall < -5*60:
		return "The device is late, it may have no power or internet. Waiting for it, 30 minutes at most."
	case news.NextCall < 60:
		return "The device calls again within a minute."
	}
	return fmt.Sprintf("The device calls again within %d minutes.", (news.NextCall+59)/60)
}
