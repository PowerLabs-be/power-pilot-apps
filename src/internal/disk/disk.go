// Package disk keeps small files in a way that survives a power cut.
package disk

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io/fs"
	"log"
	"os"

	"golang.org/x/crypto/ssh"
)

// Write replaces a file completely or not at all.
func Write(path string, data []byte) error {
	file, err := os.OpenFile(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	err = errors.Join(err, file.Sync(), file.Close())
	if err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// Key reads the private key in a file. Without a usable one it makes a new key.
// With an error there is a key too, but the next start gets another one.
func Key(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if key, err := ssh.ParseRawPrivateKey(data); err == nil {
			if key, ok := key.(*ed25519.PrivateKey); ok {
				return *key, nil
			}
		}
		log.Printf("%s is damaged, making a new key", path)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader) // never fails
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return key, err
	}
	return key, Write(path, pem.EncodeToMemory(block))
}
