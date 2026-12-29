package trust

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

const (
	key1 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAIEBggKDA4QEhQWGBocHiAiJCYoKiwuMDI0Njg6PD4/"
	rsa  = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAAAgQC7"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOperators(t *testing.T) {
	list, err := Operators(write(t, "operators", "# comment\n\n"+key1+" kristof-key-1\n"))
	if err != nil || len(list) != 1 || list[0].Name != "kristof-key-1" {
		t.Fatalf("got %v, %v", list, err)
	}
	for name, content := range map[string]string{
		"empty":       "# nothing yet\n",
		"no name":     key1 + "\n",
		"options":     "no-touch-required " + key1 + " a\n",
		"other type":  rsa + " a\n",
		"twice":       key1 + " a\n" + key1 + " b\n",
		"html":        key1 + " <b>\n",
		"not a key":   "hello\n",
		"private key": "-----BEGIN OPENSSH PRIVATE KEY-----\n",
	} {
		if _, err := Operators(write(t, "operators", content)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestServers(t *testing.T) {
	list, err := Servers(write(t, "servers", "https://a.example/\n# b\nhttps://b.example:8443\n"))
	if err != nil || strings.Join(list, " ") != "https://a.example https://b.example:8443" {
		t.Fatalf("got %v, %v", list, err)
	}
	for _, address := range []string{"", "http://a.example", "https://", "https://a.example/path", "https://user@a.example", "ftp://localhost", "http://10.0.0.1"} {
		if _, err := Servers(write(t, "servers", address)); err == nil {
			t.Errorf("%q: accepted", address)
		}
	}
	if _, err := ServiceURL("http://127.0.0.1:8080"); err != nil {
		t.Error("a test on this computer needs no certificate:", err)
	}
}

// The ID is on the screens of clients and in the notes of operators, so it may
// never change.
func TestDeviceID(t *testing.T) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key1))
	if err != nil {
		t.Fatal(err)
	}
	id := DeviceID(key)
	if id != "EVZ4-WSAY-YCAO-MGHB" {
		t.Errorf("got %s", id)
	}
	for _, typed := range []string{id, strings.ToLower(id), strings.ReplaceAll(id, "-", ""), " " + id + " "} {
		if got, err := ParseDeviceID(typed); err != nil || got != id {
			t.Errorf("%q gives %q, %v", typed, got, err)
		}
	}
	for _, typed := range []string{"", "ABCD", id + "A", "0189-0189-0189-0189", "-oProxyCommand=x"} {
		if _, err := ParseDeviceID(typed); err == nil {
			t.Errorf("%q: accepted", typed)
		}
	}
}
