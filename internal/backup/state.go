package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// state is what survives a restart, so that a restart in the middle of an
// outage neither repeats a notification nor loses the one that ends it. It
// holds no credential.
type state struct {
	// Target is where the last successful backup went.
	Target      string    `json:"target,omitempty"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	LastCommit  string    `json:"last_commit,omitempty"`
	// Failures counts the failures since the last success.
	Failures int `json:"failures,omitempty"`
	// Notified says that the person knows about the current failures.
	Notified bool `json:"notified,omitempty"`
	// Withheld are the files the person knows are not backed up.
	Withheld []string `json:"withheld,omitempty"`
}

func loadState(file string) state {
	var s state
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &s) != nil {
		return state{}
	}
	return s
}

func (s state) save(file string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	temporary := file + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, file)
}
