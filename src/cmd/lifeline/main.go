// Command lifeline is what an operator uses to reach the devices of clients. The
// ssh program of his computer does everything with keys: this only writes its
// configuration and starts it.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/command"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

const usage = `lifeline: help a client whose system can't be reached

  lifeline setup <url> [<fallback url>] <key of the service> --key <file> [--agent <socket>]
                                          with --agent, the file of the public key
  lifeline list
  lifeline add <client> <device ID>       use the ID on the client's Lifeline page
  lifeline remove <client>
  lifeline run <client> <command>         lifeline run <client> help lists them
  lifeline open <client> [--page]         the screens of the client, or only the Lifeline page

add, run and open take --via host:port, to go through the tunnel and not through the service.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if exit.ExitCode() == 255 { // of ssh itself, and not of the device
				fmt.Fprintln(os.Stderr, "lifeline: no connection. When you were late with your key or the service just restarted, run it again.")
			}
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "lifeline:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	flags := flag.NewFlagSet("lifeline "+args[0], flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	key := flags.String("key", "", "")
	agent := flags.String("agent", "", "")
	via := flags.String("via", "", "")
	onlyPage := flags.Bool("page", false, "")
	words, err := parse(flags, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	need := func(n int) error {
		if len(words) != n {
			return errors.New("that is not how it works. lifeline without anything shows how")
		}
		return nil
	}

	c, err := loadConfig()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "setup":
		if len(words) < 2 {
			return need(2)
		}
		last := len(words) - 1
		return c.setup(ctx, words[:last], words[last], *key, *agent)
	case "proxy":
		return proxy(ctx, c.URLs)
	case "list":
		return list(c)
	case "add":
		if err := need(2); err != nil {
			return err
		}
		return add(ctx, c, words[0], words[1], *via)
	case "remove":
		if err := need(1); err != nil {
			return err
		}
		return c.remove(words[0])
	case "run":
		if len(words) < 2 {
			return need(2)
		}
		return runCommand(c, words[0], strings.Join(words[1:], " "), *via)
	case "open":
		if err := need(1); err != nil {
			return err
		}
		return open(c, words[0], *onlyPage, *via)
	}
	return fmt.Errorf("unknown command %q. lifeline without anything shows how it works", args[0])
}

// parse allows options before and after the other words. --yes is for the device.
func parse(flags *flag.FlagSet, args []string) (words []string, err error) {
	for len(args) > 0 {
		if args[0] == "--yes" {
			words, args = append(words, args[0]), args[1:]
			continue
		}
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		if args = flags.Args(); len(args) > 0 {
			words, args = append(words, args[0]), args[1:]
		}
	}
	return words, nil
}

func add(ctx context.Context, c *config, name, typed, via string) error {
	id, err := trust.ParseDeviceID(typed)
	if err != nil {
		return err
	}
	if via != "" {
		key, err := hostKey(ctx, via)
		if err != nil {
			return err
		}
		return c.add(name, id, key)
	}
	devices, err := fetchList(c)
	if err != nil {
		return err
	}
	for _, d := range devices {
		if d.ID != id {
			continue
		}
		key, err := message.ParseKey(d.Key)
		if err != nil {
			return fmt.Errorf("the service gave a strange key for this device: %w", err)
		}
		return c.add(name, id, key)
	}
	return fmt.Errorf("the service never heard of %s. Is the ID right, and is the internet of the client working?", id)
}

func runCommand(c *config, name, line, via string) error {
	// Checking it here saves waiting ten minutes for "unknown command"
	parsed, err := command.Parse(line)
	var needsYes command.NeedsYes
	if errors.As(err, &needsYes) {
		fmt.Printf("%s for %s. %s\nGo on? [y/N] ", parsed.Name, name, needsYes.Warning)
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
			return errors.New("stopped, nothing was done")
		}
		line += " --yes"
	} else if err != nil {
		return err
	}
	ssh, err := c.ssh(name, via)
	if err != nil {
		return err
	}
	ssh.Args = append(ssh.Args, "--", name, line)
	ssh.Stdin, ssh.Stdout, ssh.Stderr = nil, os.Stdout, os.Stderr
	return ssh.Run()
}

func fetchList(c *config) ([]message.Device, error) {
	ssh, err := c.ssh(serviceName, "")
	if err != nil {
		return nil, err
	}
	ssh.Args = append(ssh.Args, "--", serviceName, "list")
	// What the service says also comes out here. As this is not a screen for ssh, it
	// does not say itself that the key waits for a touch
	ssh.Stderr = screen{os.Stderr}
	fmt.Fprintln(os.Stderr, "Logging in at the service. A hardware key wants its PIN and a touch.")
	out, err := ssh.Output()
	if err != nil {
		return nil, err
	}
	var devices []message.Device
	err = json.Unmarshal(out, &devices)
	return devices, err
}
