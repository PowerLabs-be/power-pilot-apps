// Package trust reads the two files in an image that say who may connect and
// which service to call. It also knows how a device gets its ID.
package trust

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

// KeyTypes are the kinds of key an operator can have.
var KeyTypes = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256}

var operatorName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._@-]{0,39}$`)

type Operator struct {
	Name string
	Key  ssh.PublicKey
}

// Operators reads the public keys that may log in.
func Operators(dir string) ([]Operator, error) {
	lines, err := entries(filepath.Join(dir, "operators"))
	if err != nil {
		return nil, err
	}
	var operators []Operator
	for _, line := range lines {
		key, name, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
		switch {
		case err != nil:
			return nil, fmt.Errorf("operators: %q: %w", line, err)
		case len(options) > 0:
			// Ignoring something like verify-required would be a nasty surprise
			return nil, fmt.Errorf("operators: %q: options are not supported", line)
		case !slices.Contains(KeyTypes, key.Type()):
			return nil, fmt.Errorf("operators: a key of type %s can't be used", key.Type())
		case !operatorName.MatchString(name):
			return nil, fmt.Errorf("operators: %q: the name after the key is missing or has odd characters", line)
		}
		for _, other := range operators {
			if other.Name == name || bytes.Equal(other.Key.Marshal(), key.Marshal()) {
				return nil, fmt.Errorf("operators: %s is there twice", name)
			}
		}
		operators = append(operators, Operator{name, key})
	}
	return operators, nil
}

// Servers reads the addresses of the service, the main one first.
func Servers(dir string) ([]string, error) {
	lines, err := entries(filepath.Join(dir, "servers"))
	if err != nil {
		return nil, err
	}
	for i, line := range lines {
		if lines[i], err = ServiceURL(line); err != nil {
			return nil, fmt.Errorf("servers: %w", err)
		}
	}
	return lines, nil
}

// ServiceURL checks the address of a service. Plain http never leaves the
// computer, that is for tests.
func ServiceURL(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	loopback := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", fmt.Errorf("%q does not start with https://", address)
	}
	if u.Hostname() == "" || strings.Trim(u.Path, "/") != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is more, or less, than https://name", address)
	}
	return u.Scheme + "://" + u.Host, nil
}

func entries(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" && line[0] != '#' {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("%s has no entry yet, see docs/SETUP.md", file)
	}
	return lines, nil
}

// DeviceID is the first 80 bits of the SHA-256 of the public key: short enough
// to type, too long to find a second key for.
func DeviceID(key ssh.PublicKey) string {
	sum := sha256.Sum256(key.Marshal())
	return group(base32.StdEncoding.EncodeToString(sum[:10]))
}

// ParseDeviceID accepts an ID as people type it and returns it as we write it.
func ParseDeviceID(text string) (string, error) {
	plain := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(text))
	if raw, err := base32.StdEncoding.DecodeString(plain); err != nil || len(raw) != 10 {
		return "", errors.New("a device ID looks like ABCD-EFGH-IJKL-2345")
	}
	return group(plain), nil
}

func group(id string) string {
	return id[:4] + "-" + id[4:8] + "-" + id[8:12] + "-" + id[12:]
}
