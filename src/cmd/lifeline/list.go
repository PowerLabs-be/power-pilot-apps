package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

func list(c *config) error {
	devices, err := fetchList(c)
	if err != nil {
		return err
	}
	fmt.Print(table(c, devices, time.Now()))
	return nil
}

func table(c *config, devices []message.Device, now time.Time) string {
	names := map[string]string{}
	for _, name := range c.clients() {
		names[trust.DeviceID(c.known[name])] = name
	}
	type row struct{ name, text string }
	var rows []row
	for _, d := range devices {
		// The ID comes from the key, not from what the service says next to it
		key, err := message.ParseKey(d.Key)
		if err != nil {
			continue
		}
		id := trust.DeviceID(key)
		name := names[id]
		if name == "" {
			name = "(new)"
		}
		delete(names, id)
		m := d.Message
		seen := now.Sub(time.Unix(d.LastSeen, 0)).Round(time.Minute)
		rows = append(rows, row{name, strings.Join([]string{
			id, state(d, now), short(seen), m.App, m.Core, m.Supervisor, m.OS, m.Machine, strings.Join(warnings(d), ", ")}, "\t")})
	}
	for id, name := range names {
		rows = append(rows, row{name, id + "\tnever called\t\t\t\t\t\t\t"})
	}
	slices.SortFunc(rows, func(a, b row) int { return strings.Compare(a.name+a.text, b.name+b.text) })

	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "CLIENT\tDEVICE ID\tSTATE\tSEEN\tLIFELINE\tCORE\tSUPERVISOR\tOS\tMACHINE\tWARNINGS")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\n", r.name, clean(r.text, "\t"))
	}
	w.Flush()
	if len(rows) == 0 {
		b.WriteString("No device called yet.\n")
	}
	return b.String()
}

func state(d message.Device, now time.Time) string {
	switch {
	case now.Sub(time.Unix(d.NextCall, 0)) > 15*time.Minute:
		return "SILENT"
	case !d.Message.CoreReachable:
		return "CORE DOWN"
	case d.Message.SupervisorDown():
		return "SUPERVISOR DOWN"
	case d.Message.TunnelDown():
		return "TUNNEL DOWN"
	}
	return "ok"
}

func warnings(d message.Device) (list []string) {
	m := d.Message
	if d.Doubled {
		list = append(list, "TWO BOXES USE THIS ID")
	}
	if m.SupervisorState != "running" {
		list = append(list, "Supervisor "+m.SupervisorState)
	}
	if m.CoreSafeMode {
		list = append(list, "Core in safe mode")
	}
	if !m.RemoteAccess {
		list = append(list, "access is off")
	}
	if m.Tunnel != "started" {
		list = append(list, "tunnel app "+m.Tunnel)
	}
	if m.TunnelCheck != "ok" && m.TunnelCheck != "off" {
		list = append(list, "tunnel check "+m.TunnelCheck)
	}
	if strings.HasPrefix(m.DiskFree, "less") {
		list = append(list, m.DiskFree+" free")
	}
	if m.DateSkipped {
		list = append(list, "wrong clock")
	}
	if m.Repair != nil && m.Repair.HoursAgo < 48 {
		list = append(list, fmt.Sprintf("%s %dh ago", m.Repair.What, m.Repair.HoursAgo))
	}
	return list
}

func short(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(max(d, 0).Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// clean keeps text of the service from controlling the screen. All control
// characters go, but for these.
func clean(text, but string) string {
	return strings.Map(func(r rune) rune {
		if (r < ' ' || r >= 0x7f && r < 0xa0) && !strings.ContainsRune(but, r) {
			return -1
		}
		return r
	}, text)
}

// screen shows lines of text of the service.
type screen struct{ io.Writer }

func (s screen) Write(p []byte) (int, error) {
	_, err := io.WriteString(s.Writer, clean(string(p), "\t\n"))
	return len(p), err
}
