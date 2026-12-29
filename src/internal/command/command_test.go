package command

import (
	"errors"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for line, want := range map[string]Command{
		"status":                         {Name: "status"},
		"restart-tunnel":                 {Name: "restart-tunnel"},
		"restart-core --yes":             {Name: "restart-core"},
		"core-version 2026.12.4 --yes":   {Name: "core-version", Version: "2026.12.4"},
		"core-version 2026.12.4.1 --yes": {Name: "core-version", Version: "2026.12.4.1"},
		"core-version 2026.12.0b3 --yes": {Name: "core-version", Version: "2026.12.0b3"},
		"release-core":                   {Name: "release-core"},
		"status --yes":                   {Name: "status"},
	} {
		if got, err := Parse(line); err != nil || got != want {
			t.Errorf("%q gives %v, %v", line, got, err)
		}
	}
	for _, line := range []string{
		"", " ", "--yes", "status ", "status  --yes", "status now", "STATUS", "sh", "/bin/sh", "status;reboot",
		"status\nreboot", "restart-core && reboot --yes", "core-version --yes", "core-version latest --yes",
		"core-version 2026.13.1 --yes", "core-version 2026.12.4/../x --yes", "core-version 2026.12.4\n --yes",
		"core-version 2026.12.4 2026.12.5 --yes", "reboot --yes --yes",
	} {
		if got, err := Parse(line); err == nil {
			t.Errorf("%q: accepted as %v", line, got)
		}
	}
}

func TestInterruptingNeedsYes(t *testing.T) {
	for _, line := range []string{"restart-core", "safe-mode", "core-version 2026.12.4", "hold-core", "reboot"} {
		_, err := Parse(line)
		if !errors.As(err, new(NeedsYes)) {
			t.Errorf("%q: %v", line, err)
		}
	}
	if !strings.Contains(Help(), "* reboot") {
		t.Error("help does not say that reboot interrupts")
	}
}
