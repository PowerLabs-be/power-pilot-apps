package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/disk"
)

const (
	journalMax  = 200
	journalKeep = 150 // after it is full, so not every entry rewrites the file
)

// entry is one thing that Lifeline or an operator did. The page translates it,
// so it has names of commands and reasons, not sentences.
type entry struct {
	Time   time.Time `json:"time"`
	What   string    `json:"what"`             // a command, "web" or "new-id"
	Detail string    `json:"detail,omitempty"` // the version of core-version
	By     string    `json:"by,omitempty"`     // the operator, empty for what we did ourselves
	Why    string    `json:"why,omitempty"`    // for what we did ourselves
	Failed string    `json:"failed,omitempty"` // what went wrong
}

func (e entry) String() string {
	who, what := "automatic", e.What
	if e.By != "" {
		who = "by " + e.By
	}
	if e.Detail != "" {
		what += " " + e.Detail
	}
	line := fmt.Sprintf("%-15s %s", what, who)
	if e.Why != "" {
		line += ", because: " + e.Why
	}
	if e.Failed != "" {
		line += ", FAILED: " + e.Failed
	}
	return line
}

// journal keeps the last entries in a file with a line for each.
type journal struct {
	file string

	mu      sync.Mutex
	entries []entry
}

func openJournal(file string) *journal {
	j := &journal{file: file}
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("log: %v", err)
	}
	for line := range bytes.Lines(data) {
		var e entry
		// A power cut can leave half a line
		if json.Unmarshal(line, &e) == nil && e.What != "" {
			j.entries = append(j.entries, e)
		}
	}
	j.entries = j.entries[max(0, len(j.entries)-journalMax):]
	if len(data) > 0 && data[len(data)-1] != '\n' {
		j.append([]byte("\n"))
	}
	return j
}

func (j *journal) add(e entry) {
	log.Print(e)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, e)
	if err := j.save(e); err != nil {
		log.Printf("log: %v", err)
	}
}

func (j *journal) save(e entry) error {
	if len(j.entries) > journalMax {
		j.entries = append([]entry(nil), j.entries[len(j.entries)-journalKeep:]...)
		var all bytes.Buffer
		for _, e := range j.entries {
			json.NewEncoder(&all).Encode(e)
		}
		return disk.Write(j.file, all.Bytes())
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return j.append(append(line, '\n'))
}

func (j *journal) append(line []byte) error {
	file, err := os.OpenFile(j.file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(line)
	return errors.Join(err, file.Close())
}

// newest returns a copy, the newest entry first.
func (j *journal) newest() []entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	list := make([]entry, 0, len(j.entries))
	for i := len(j.entries) - 1; i >= 0; i-- {
		list = append(list, j.entries[i])
	}
	return list
}
