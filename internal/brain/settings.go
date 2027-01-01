package brain

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// NodeSettings is what can be changed on a node while gocalis runs (the "set"
// command). As a change, a nil field is left as it is; as a node's settings,
// a nil field is one the node does not have.
type NodeSettings struct {
	// Wake switches the node's wake word. Off, its detections are ignored: no
	// reply, no chime, no event. Only a node with a wake word (kws.enabled)
	// has it.
	Wake *bool `json:"wake,omitempty"`
}

// Empty tells whether the change changes nothing.
func (s NodeSettings) Empty() bool { return s.Wake == nil }

// NodeStatus is one node for whoever keeps track of them from outside: what it is
// doing, and its settings (those asked for, while it is not up yet).
type NodeStatus struct {
	NodeID   string       `json:"node_id"`
	Settings NodeSettings `json:"settings"`
	NodeActivity
}

// settingsStore holds what was set on each node, by node id: a setting
// outlives the node's registration, so it can be sent before the node is up
// and is still there after the node comes back. With a file it outlives
// gocalis too.
type settingsStore struct {
	mu sync.Mutex
	// declared tells, for every node gocalis is to have, whether it has a
	// wake word: the configured ones, and those that registered.
	declared map[string]bool
	// set holds the settings that differ from the configuration's.
	set  map[string]NodeSettings
	file string
}

type settingsFile struct {
	Nodes map[string]NodeSettings `json:"nodes"`
}

// Declare tells the brain of a node it is going to have and whether that node
// has a wake word, so that settings for it are taken before it registers.
func (b *Brain) Declare(nodeID string, hasWake bool) {
	b.settings.mu.Lock()
	defer b.settings.mu.Unlock()
	b.settings.declared[nodeID] = hasWake
}

// declared tells whether gocalis has, or is to have, the node.
func (b *Brain) declared(nodeID string) bool {
	b.settings.mu.Lock()
	defer b.settings.mu.Unlock()
	_, known := b.settings.declared[nodeID]
	return known
}

// LoadSettings reads the settings kept in file and keeps later changes there.
// Call it after Declare and before the nodes register. A file that is not
// there yet is not an error; settings for nodes that are not declared, or
// that they do not have, are dropped.
func (b *Brain) LoadSettings(file string) error {
	s := &b.settings
	s.mu.Lock()
	defer s.mu.Unlock()
	s.file = file
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var kept settingsFile
	if err := json.Unmarshal(data, &kept); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	for id, settings := range kept.Nodes {
		hasWake, known := s.declared[id]
		if !known || (settings.Wake != nil && !hasWake) {
			log.Printf("[Brain] %s: settings of '%s' dropped (no such node, or it has no wake word)\n", file, id)
			continue
		}
		if override := overrideOf(settings); !override.Empty() {
			s.set[id] = override
			log.Printf("[Brain] Node '%s' starts with the settings kept in %s: %s\n", id, file, describe(override))
		}
	}
	return nil
}

// Set changes settings on a node, or with nodeID "all" on every node that has
// them, and returns each node it changed with its settings now. A node that is
// declared but not up yet takes them when it registers. It fails for a node
// gocalis does not have, and for a setting the node does not have.
func (b *Brain) Set(nodeID string, change NodeSettings) ([]NodeStatus, error) {
	if change.Empty() {
		return nil, errors.New("no setting to change")
	}
	s := &b.settings
	s.mu.Lock()
	defer s.mu.Unlock()

	var ids []string
	if nodeID == "all" {
		for id, hasWake := range s.declared {
			if hasWake {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return nil, errors.New("no node has a wake word")
		}
		sort.Strings(ids)
	} else {
		hasWake, known := s.declared[nodeID]
		if !known {
			return nil, fmt.Errorf("unknown node %q", nodeID)
		}
		if !hasWake {
			return nil, errors.New("the node has no wake word (kws.enabled is false)")
		}
		ids = []string{nodeID}
	}

	for _, id := range ids {
		merged := s.set[id]
		merged.Wake = change.Wake
		if merged = overrideOf(merged); merged.Empty() {
			delete(s.set, id)
		} else {
			s.set[id] = merged
		}
		if h := b.GetNodeHandle(id); h != nil {
			h.apply(merged)
		}
	}
	if err := s.save(); err != nil {
		// The change stands for as long as gocalis runs.
		log.Printf("[Brain] Settings not kept in %s: %v\n", s.file, err)
	}
	changed := make([]NodeStatus, 0, len(ids))
	for _, id := range ids {
		changed = append(changed, b.statusLocked(id))
	}
	return changed, nil
}

// NodeStatus describes one node; ok is false for a node gocalis does not have.
func (b *Brain) NodeStatus(nodeID string) (status NodeStatus, ok bool) {
	b.settings.mu.Lock()
	defer b.settings.mu.Unlock()
	if _, ok := b.settings.declared[nodeID]; !ok {
		return NodeStatus{}, false
	}
	return b.statusLocked(nodeID), true
}

// NodeIDs lists every node gocalis has or is going to have, sorted.
func (b *Brain) NodeIDs() []string {
	b.settings.mu.Lock()
	defer b.settings.mu.Unlock()
	ids := make([]string, 0, len(b.settings.declared))
	for id := range b.settings.declared {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// statusLocked is NodeStatus with the store's lock held.
func (b *Brain) statusLocked(id string) NodeStatus {
	status := NodeStatus{NodeID: id}
	if h := b.GetNodeHandle(id); h != nil {
		status.NodeActivity = h.State()
	}
	if b.settings.declared[id] {
		on := b.settings.set[id].Wake == nil // the only override there is: off
		status.Settings.Wake = &on
	}
	return status
}

// overrideOf keeps of settings what differs from the configuration's: a wake
// word is on unless switched off.
func overrideOf(settings NodeSettings) NodeSettings {
	if settings.Wake != nil && *settings.Wake {
		settings.Wake = nil
	}
	return settings
}

func describe(settings NodeSettings) string {
	data, _ := json.Marshal(settings)
	return string(data)
}

// save writes the settings to the file, if there is one, replacing it in one
// step. The store's lock is held.
func (s *settingsStore) save() error {
	if s.file == "" {
		return nil
	}
	data, err := json.MarshalIndent(settingsFile{Nodes: s.set}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.file), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.file), filepath.Base(s.file)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.file)
}
