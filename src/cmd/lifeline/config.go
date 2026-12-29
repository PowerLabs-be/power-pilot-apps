package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/disk"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

// serviceName is what ssh calls the service. No client can have this name.
const serviceName = "lifeline-service"

// These names go on the command line of ssh, so none may look like an option
var clientName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// config is the file config. The clients are in known_hosts, with the key of
// their device: that is all we need to know of them.
type config struct {
	URLs  []string `json:"urls"` // of the service, the main one first
	Key   string   `json:"key"`  // file, with an agent that of the public key
	Agent string   `json:"agent,omitempty"`

	dir   string
	known map[string]ssh.PublicKey
}

func loadConfig() (*config, error) {
	dir := os.Getenv("LIFELINE_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".config", "lifeline")
	}
	c := &config{dir: dir, known: map[string]ssh.PublicKey{}}
	data, err := os.ReadFile(c.file("config"))
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err == nil {
		err = json.Unmarshal(data, c)
	}
	if err != nil {
		return nil, err
	}
	hosts, err := os.ReadFile(c.file("known_hosts"))
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(hosts)) {
		name, text, _ := strings.Cut(strings.TrimSpace(line), " ")
		key, err := message.ParseKey(text)
		if err != nil {
			return nil, fmt.Errorf("known_hosts, %s: %w", name, err)
		}
		c.known[name] = key
	}
	return c, nil
}

func (c *config) file(name string) string { return filepath.Join(c.dir, name) }

func (c *config) clients() []string {
	var names []string
	for name := range c.known {
		if name != serviceName {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (c *config) save() error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	var hosts strings.Builder
	for _, name := range append(c.clients(), serviceName) {
		fmt.Fprintf(&hosts, "%s %s\n", name, message.AuthorizedKey(c.known[name]))
	}
	return errors.Join(
		disk.Write(c.file("known_hosts"), []byte(hosts.String())),
		c.writeSSHConfig(),
		disk.Write(c.file("config"), append(data, '\n')),
	)
}

func (c *config) writeSSHConfig() error {
	settings, err := c.sshConfig()
	if err != nil {
		return err
	}
	if now, err := os.ReadFile(c.file("ssh_config")); err == nil && string(now) == settings {
		return nil
	}
	return disk.Write(c.file("ssh_config"), []byte(settings))
}

func (c *config) setup(ctx context.Context, urls []string, fingerprint, keyFile, agent string) error {
	if keyFile == "" {
		return errors.New("which key do you use? Add --key and its file, or that of the public key when it is in an --agent")
	}
	keyFile, err := filepath.Abs(keyFile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(keyFile); err != nil {
		return err
	}
	c.URLs, c.Key, c.Agent = nil, keyFile, agent
	for _, url := range urls {
		url, err := trust.ServiceURL(url)
		if err != nil {
			return err
		}
		conn, _, err := dialService(ctx, []string{url})
		if err != nil {
			return err
		}
		key, err := serverKey(conn)
		if err != nil {
			return err
		}
		if found := ssh.FingerprintSHA256(key); found != fingerprint {
			return fmt.Errorf("%s is not our service, or its key changed. It has the key\n  %s\nand not\n  %s", url, found, fingerprint)
		}
		c.URLs = append(c.URLs, url)
		c.known[serviceName] = key
	}
	if err := c.save(); err != nil {
		return err
	}
	fmt.Println("Ready. lifeline list shows the devices.")
	return nil
}

func (c *config) add(name, id string, key ssh.PublicKey) error {
	if !clientName.MatchString(name) || name == serviceName {
		return errors.New("a client name has small letters, digits and -")
	}
	// The service or the tunnel gave this key, and could lie
	if found := trust.DeviceID(key); found != id {
		return fmt.Errorf("DON'T TRUST THIS: the key belongs to %s and not to %s", found, id)
	}
	if old := c.known[name]; old != nil && trust.DeviceID(old) != id {
		return fmt.Errorf("%s is already device %s. Remove it first if that device is gone", name, trust.DeviceID(old))
	}
	for _, other := range c.clients() {
		if other != name && trust.DeviceID(c.known[other]) == id {
			return fmt.Errorf("this device is already %s", other)
		}
	}
	c.known[name] = key
	if err := c.save(); err != nil {
		return err
	}
	fmt.Printf("%s is device %s. Try: lifeline run %s status\n", name, id, name)
	return nil
}

func (c *config) remove(name string) error {
	if name == serviceName || c.known[name] == nil {
		return fmt.Errorf("there is no client %q", name)
	}
	delete(c.known, name)
	return c.save()
}

// ssh starts the ssh program with our settings only, not those of the user.
func (c *config) ssh(name, via string) (*exec.Cmd, error) {
	if c.known[serviceName] == nil || c.Key == "" {
		return nil, errors.New("run lifeline setup first")
	}
	if c.known[name] == nil {
		return nil, fmt.Errorf("there is no client %q. lifeline list shows them, lifeline add makes one", name)
	}
	// It has the path of this program in it, which changes with a new version, and
	// the one of this folder, which can come from a backup of another computer
	if err := c.writeSSHConfig(); err != nil {
		return nil, err
	}
	args := []string{"-F", c.file("ssh_config")}
	if via != "" {
		host, port, err := net.SplitHostPort(via)
		if err != nil || host == "" || strings.HasPrefix(host, "-") {
			return nil, fmt.Errorf("--via needs host:port, not %q", via)
		}
		args = append(args, "-o", "ProxyCommand=none", "-o", "HostName="+host, "-o", "Port="+port)
	}
	return exec.Command("ssh", args...), nil
}

// sshConfig writes the file so that ssh -F <file> <client> <command> works too.
func (c *config) sshConfig() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	for _, path := range []string{self, c.dir, c.Key, c.Agent} {
		if strings.ContainsAny(path, "\"'`$%\r\n") {
			return "", fmt.Errorf("ssh can't handle the path %q", path)
		}
	}
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	p("# lifeline writes this file, so changes get lost")
	p("Host %s", serviceName)
	p("  ProxyCommand \"%s\" proxy", self)
	p("  HostKeyAlias %s", serviceName)
	for _, name := range c.clients() {
		p("Host %s", name)
		p("  HostName %s", trust.DeviceID(c.known[name]))
		p("  Port 22")
		p("  ProxyCommand ssh -F \"%s\" -W %%h:%%p %s", c.file("ssh_config"), serviceName)
		p("  HostKeyAlias %s", name)
	}
	p("Host *")
	p("  User operator")
	p("  IdentityFile \"%s\"", c.Key)
	p("  IdentitiesOnly yes") // so nobody sees which other keys the agent has
	if c.Agent != "" {
		p("  IdentityAgent \"%s\"", c.Agent)
	}
	p("  PreferredAuthentications publickey")
	p("  UserKnownHostsFile \"%s\"", c.file("known_hosts"))
	p("  GlobalKnownHostsFile none")
	p("  StrictHostKeyChecking yes")
	p("  UpdateHostKeys no")
	p("  HostKeyAlgorithms ssh-ed25519")
	p("  ForwardAgent no")
	p("  RequestTTY no")
	p("  ExitOnForwardFailure yes")
	p("  ServerAliveInterval 30")
	return b.String(), nil
}

var errGotKey = errors.New("got the key")

// serverKey reads the key of an SSH server without logging in.
func serverKey(conn net.Conn) (key ssh.PublicKey, err error) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	_, _, _, err = ssh.NewClientConn(conn, "", &ssh.ClientConfig{
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			key = k
			return errGotKey
		},
	})
	if key == nil {
		return nil, err
	}
	return key, nil
}

func hostKey(ctx context.Context, address string) (ssh.PublicKey, error) {
	conn, err := (&net.Dialer{Timeout: 20 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	return serverKey(conn)
}
