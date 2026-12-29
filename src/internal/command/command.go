// Package command is the fixed list of what an operator can ask a device. The
// app and the operator tool both use it.
package command

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type Command struct {
	Name    string
	Version string // only of core-version
}

type kind struct {
	name    string
	help    string
	warning string // what the people in the house notice or lose, if anything
}

var kinds = []kind{
	{"help", "this list", ""},
	{"status", "how the device is doing, in a few lines", ""},
	{"diagnose", "everything that helps to find a problem, with the last lines of the logs", ""},
	{"log", "what Lifeline repaired and what operators did", ""},
	{"restart-tunnel", "restart the tunnel app, or start it when it is stopped", ""},
	{"restart-core", "restart Core", "The home does not respond for some minutes."},
	{"safe-mode", "start Core without custom integrations, until its next restart", "The home does not respond for some minutes, and custom integrations stay off until the next restart of Core."},
	{"core-version", "install this version of Core: core-version 2026.12.4", "The home does not respond while another version of Core is installed. There is no backup first: that needs a running Core. An older version may not understand the data of a newer one."},
	{"hold-core", "keep Core off and restart the device: the way out when the Supervisor keeps waiting for a hanging Core", "The whole device restarts, and the home does not respond until you use release-core."},
	{"release-core", "start Core again after hold-core", ""},
	{"delete-backups", "delete the backups on the device, but not the newest one with Core in it: the way out when its disk is full", "All backups on the device are gone after this, but for the newest one with Core in it. Copies elsewhere stay."},
	{"reboot", "restart the whole device", "The whole device restarts. The home does not respond for some minutes."},
}

var coreVersion = regexp.MustCompile(`^20\d\d\.([1-9]|1[0-2])\.\d{1,2}(\.\d{1,2}|b\d{1,2})?$`)

// NeedsYes is the error for a command with a warning but without --yes.
type NeedsYes struct{ Warning string }

func (e NeedsYes) Error() string { return e.Warning + " Add --yes to do it." }

// Parse accepts a command of the list and nothing else.
func Parse(line string) (Command, error) {
	if line == "" {
		return Command{}, errors.New("there is no shell here, only commands. Try help")
	}
	words := strings.Split(line, " ")
	yes := len(words) > 1 && words[len(words)-1] == "--yes"
	if yes {
		words = words[:len(words)-1]
	}
	for _, k := range kinds {
		if k.name != words[0] {
			continue
		}
		c := Command{Name: k.name}
		if k.name == "core-version" {
			if len(words) != 2 || !coreVersion.MatchString(words[1]) {
				return c, errors.New("core-version needs one version, like core-version 2026.12.4")
			}
			c.Version = words[1]
		} else if len(words) > 1 {
			return c, fmt.Errorf("%s takes nothing after it", k.name)
		}
		if k.warning != "" && !yes {
			return c, NeedsYes{k.warning}
		}
		return c, nil
	}
	return Command{}, errors.New("unknown command, try help")
}

// Help lists the commands.
func Help() string {
	var b strings.Builder
	for _, k := range kinds {
		star := " "
		if k.warning != "" {
			star = "*"
		}
		fmt.Fprintf(&b, "%s %-15s %s\n", star, k.name, k.help)
	}
	b.WriteString("\n* interrupts the home or deletes something, and needs --yes\n")
	return b.String()
}
