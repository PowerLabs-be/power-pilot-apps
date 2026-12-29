package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// open forwards a free port of this computer to the device and shows it in the
// browser, until ctrl-C.
func open(c *config, name string, onlyPage bool, via string) error {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	local := free.Addr().String()
	free.Close()

	target := "core"
	if onlyPage {
		target = "page"
	}
	ssh, err := c.ssh(name, via)
	if err != nil {
		return err
	}
	ssh.Args = append(ssh.Args, "-N", "-L", local+":"+target+":80", "--", name)
	ssh.Stdout, ssh.Stderr = os.Stdout, os.Stderr
	if err := ssh.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- ssh.Wait() }()

	// ssh listens as soon as it is logged in
	for {
		select {
		case err := <-done:
			return errors.Join(err, errors.New("the connection ended"))
		case <-time.After(300 * time.Millisecond):
		}
		if conn, err := net.DialTimeout("tcp", local, time.Second); err == nil {
			conn.Close()
			break
		}
	}
	address := "http://" + local
	if usesTLS(local) {
		address = "https://" + local
	}
	fmt.Printf("%s is on %s until you press ctrl-C, 60 minutes at most.\n", name, address)
	if err := browse(address); err != nil {
		fmt.Fprintln(os.Stderr, "open this address yourself:", err)
	}
	return <-done
}

func usesTLS(address string) bool {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := tls.DialWithDialer(dialer, "tcp", address, &tls.Config{InsecureSkipVerify: true}) // SSH already proves who it is
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func browse(address string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", address).Run()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", address).Run()
	}
	return exec.Command("xdg-open", address).Run()
}
