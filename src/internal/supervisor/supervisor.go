// Package supervisor talks to the Supervisor of the device. The API still says
// "addons" where the interface says apps.
package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	shortCall = 30 * time.Second
	// A start of Core answers when Core runs. With a Core that hangs that can take
	// 25 minutes, and longer while it changes its database.
	longCall = 2 * time.Hour
	maxBody  = 1 << 20
)

type Client struct {
	http  *http.Client
	token string
}

// New uses the socket of the app. A Supervisor from before 2026.12 has none, and
// gives a token instead.
func New(socket, token string) *Client {
	transport := &http.Transport{MaxIdleConns: 4, IdleConnTimeout: time.Minute}
	if socket != "" {
		token = ""
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
	}
	return &Client{&http.Client{Transport: transport}, token}
}

// Refusal is an answer of the Supervisor that is not ok.
type Refusal struct {
	Key     string
	Message string
}

func (r *Refusal) Error() string {
	switch {
	case r.Key == "system_not_ready_error" || strings.HasPrefix(r.Message, "System is not ready"):
		return "the Supervisor is still starting, or busy with a backup or restore, and refuses this until it is done. " +
			"With a Core that hangs that takes 20 to 50 minutes. hold-core is the way out"
	case strings.Contains(r.Message, "Another job is running"):
		return "the Supervisor is still busy with an earlier start, stop or update. status shows with what"
	case strings.Contains(r.Message, "database migration"):
		return "Core is changing its database. Stopping it now can damage the history, so wait until it is done"
	case strings.HasPrefix(r.Message, "Unknown error"):
		return "it did not work. After a start of Core that means that Core stopped or hangs, and diagnose shows its log"
	}
	return "the Supervisor says: " + r.Message
}

func (c *Client) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://supervisor"+path, payload)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("no answer from the Supervisor: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		refusal := &Refusal{Message: response.Status}
		var answer struct {
			Message string `json:"message"`
			Key     string `json:"error_key"`
		}
		if json.Unmarshal(data, &answer) == nil && answer.Message != "" {
			refusal.Message, refusal.Key = answer.Message, answer.Key
		} else if strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") {
			refusal.Message = string(data[:min(len(data), 300)])
		}
		return nil, refusal
	}
	return data, nil
}

func get[T any](ctx context.Context, c *Client, path string) (T, error) {
	var answer struct {
		Data T `json:"data"`
	}
	ctx, cancel := context.WithTimeout(ctx, shortCall)
	defer cancel()
	data, err := c.do(ctx, http.MethodGet, path, nil)
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	return answer.Data, err
}

func (c *Client) post(ctx context.Context, limit time.Duration, path string, body any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	_, err := c.do(ctx, http.MethodPost, path, body)
	return err
}

type Info struct {
	State      string `json:"state"`
	Supervisor string `json:"supervisor"`
	Core       string `json:"homeassistant"`
	OS         string `json:"hassos"`
	Machine    string `json:"machine"`
}

func (c *Client) Info(ctx context.Context) (Info, error) { return get[Info](ctx, c, "/info") }

type Core struct {
	Version  string `json:"version"`
	Boot     bool   `json:"boot"`
	Watchdog bool   `json:"watchdog"`
	Address  string `json:"ip_address"`
	Port     int    `json:"port"`
	SSL      bool   `json:"ssl"`
}

func (c *Client) Core(ctx context.Context) (Core, error) { return get[Core](ctx, c, "/core/info") }

type App struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Version string `json:"version"`
	State   string `json:"state"`

	// Only when asked for one app
	Boot     string         `json:"boot"`
	Watchdog bool           `json:"watchdog"`
	Options  map[string]any `json:"options"`
}

func (c *Client) Apps(ctx context.Context) ([]App, error) {
	list, err := get[struct {
		Apps []App `json:"addons"`
	}](ctx, c, "/addons")
	return list.Apps, err
}

func (c *Client) App(ctx context.Context, slug string) (App, error) {
	return get[App](ctx, c, "/addons/"+slug+"/info")
}

type Job struct {
	Name     string  `json:"name"`
	Progress float64 `json:"progress"`
	Stage    string  `json:"stage"`
	Done     *bool   `json:"done"` // null before it starts
}

// StartsCore is true for a job that does nothing but start Core. An update or a
// restore does that too, but has a job of its own around it.
func (j Job) StartsCore() bool {
	switch j.Name {
	case "home_assistant_core_start", "home_assistant_core_restart", "home_assistant_core_rebuild", "home_assistant_core_restart_after_problem":
		return true
	}
	return false
}

// Running returns the jobs that are not done.
func (c *Client) Running(ctx context.Context) ([]Job, error) {
	list, err := get[struct {
		Jobs []Job `json:"jobs"`
	}](ctx, c, "/jobs/info")
	var running []Job
	for _, job := range list.Jobs {
		if job.Done == nil || !*job.Done {
			running = append(running, job)
		}
	}
	return running, err
}

// DiskFree is in GB.
func (c *Client) DiskFree(ctx context.Context) (float64, error) {
	host, err := get[struct {
		DiskFree float64 `json:"disk_free"`
	}](ctx, c, "/host/info")
	return host.DiskFree, err
}

// Addresses returns the IPv4 addresses the device has in the home.
func (c *Client) Addresses(ctx context.Context) ([]netip.Addr, error) {
	network, err := get[struct {
		Interfaces []struct {
			IPv4 struct {
				Address []netip.Prefix `json:"address"`
			} `json:"ipv4"`
		} `json:"interfaces"`
	}](ctx, c, "/network/info")
	var addresses []netip.Addr
	for _, i := range network.Interfaces {
		for _, address := range i.IPv4.Address {
			addresses = append(addresses, address.Addr())
		}
	}
	return addresses, err
}

type Backup struct {
	Slug    string `json:"slug"`
	Date    string `json:"date"` // ISO 8601 in UTC
	Content struct {
		Core bool `json:"homeassistant"`
	} `json:"content"`
	Locations map[string]struct {
		Size int64 `json:"size_bytes"`
	} `json:"location_attributes"`
}

// onDevice is the location of a backup on the disk of the device itself.
const onDevice = ".local"

// Backups returns the ones on the disk of the device, the newest first.
func (c *Client) Backups(ctx context.Context) ([]Backup, error) {
	list, err := get[struct {
		Backups []Backup `json:"backups"`
	}](ctx, c, "/backups")
	backups := slices.DeleteFunc(list.Backups, func(b Backup) bool {
		_, here := b.Locations[onDevice]
		return !here
	})
	slices.SortFunc(backups, func(a, b Backup) int { return strings.Compare(b.Date, a.Date) })
	return backups, err
}

// Size is what the backup takes on the disk of the device, in GB.
func (b Backup) Size() float64 { return float64(b.Locations[onDevice].Size) / 1e9 }

// DeleteBackup leaves a copy on another disk alone.
func (c *Client) DeleteBackup(ctx context.Context, b Backup) error {
	ctx, cancel := context.WithTimeout(ctx, shortCall)
	defer cancel()
	_, err := c.do(ctx, http.MethodDelete, "/backups/"+b.Slug, map[string]any{"location": []string{onDevice}})
	return err
}

// Facts returns everything the Supervisor knows about something, for a person to
// read.
func (c *Client) Facts(ctx context.Context, path string) (map[string]any, error) {
	return get[map[string]any](ctx, c, path)
}

// Log returns the last lines of a log, like /core or /addons/<slug>.
func (c *Client) Log(ctx context.Context, of string, lines int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, shortCall)
	defer cancel()
	data, err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/logs?lines=%d&no_colors=1", of, lines), nil)
	return string(data), err
}

// KeepRunning makes the Supervisor start this app with the device, restart it
// when it hangs and keep it up to date.
func (c *Client) KeepRunning(ctx context.Context) error {
	return c.post(ctx, shortCall, "/addons/self/options",
		map[string]any{"boot": "auto", "watchdog": true, "auto_update": true})
}

// RestartApp also starts an app that is stopped.
func (c *Client) RestartApp(ctx context.Context, slug string) error {
	return c.post(ctx, longCall, "/addons/"+slug+"/restart", nil)
}

func (c *Client) RestartCore(ctx context.Context) error {
	err := c.post(ctx, longCall, "/core/restart", map[string]any{})
	var refusal *Refusal
	if errors.As(err, &refusal) && strings.HasPrefix(refusal.Message, "Container homeassistant not found") {
		return c.StartCore(ctx) // makes a new one
	}
	return err
}

// SafeMode uses rebuild, as that also works when the container is gone.
func (c *Client) SafeMode(ctx context.Context) error {
	return c.post(ctx, longCall, "/core/rebuild", map[string]any{"safe_mode": true})
}

// StartCore does nothing when Core already runs.
func (c *Client) StartCore(ctx context.Context) error {
	return c.post(ctx, longCall, "/core/start", nil)
}

func (c *Client) InstallCore(ctx context.Context, version string) error {
	return c.post(ctx, longCall, "/core/update", map[string]any{"version": version, "backup": false})
}

func (c *Client) CoreOnBoot(ctx context.Context, on bool) error {
	return c.post(ctx, shortCall, "/core/options", map[string]any{"boot": on})
}

func (c *Client) Reboot(ctx context.Context) error {
	return c.post(ctx, longCall, "/host/reboot", map[string]any{})
}
