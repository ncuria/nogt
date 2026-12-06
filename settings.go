package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// settings: the hub's options, set on its Settings page. A hub has one user, so they live on the
// hub, beside the web token, not in each browser.
type settings struct {
	StepUp bool `json:"step_up"` // ask again before sensitive actions (see stepup.go)
}

func defaultSettings() settings { return settings{StepUp: true} }

func settingsFile() string { return filepath.Join(nogtDir, "settings.json") }

// settingsStore keeps the settings in memory and on disk.
type settingsStore struct {
	mu sync.Mutex
	s  settings
}

// loadSettings reads settings.json over the defaults: a setting it doesn't mention keeps its
// default. A file that can't be read keeps every default (step-up on), and says so once.
func loadSettings() *settingsStore {
	st := &settingsStore{s: defaultSettings()}
	b, err := os.ReadFile(settingsFile())
	if err == nil {
		s := defaultSettings()
		if err = json.Unmarshal(b, &s); err == nil {
			st.s = s
		}
	}
	if err != nil && !os.IsNotExist(err) {
		logf("%s can't be read (%v): using the defaults, with step-up on", settingsFile(), err)
	}
	return st
}

func (st *settingsStore) get() settings {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.s
}

// set changes the settings and saves them; nothing changes if they can't be saved.
func (st *settingsStore) set(change func(*settings)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.s
	change(&s)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(settingsFile()), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(settingsFile(), b); err != nil {
		return err
	}
	st.s = s
	return nil
}
