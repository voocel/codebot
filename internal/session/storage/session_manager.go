package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/voocel/agentcore"
	"github.com/voocel/codebot/internal/lib/filelock"
)

type Manager struct {
	dir string
}

func NewManager(dir string) *Manager {
	return &Manager{dir: dir}
}

// List returns the sessions the user wrote in, newest first, skipping files
// that are unreadable or from another version. title returns what a message
// of the user shows as, and false for any other message. Each file is read
// only up to the user's first message, so listing costs the same however
// long the sessions ran.
func (m *Manager) List(title func(agentcore.Message) (string, bool)) ([]SessionInfo, error) {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list sessions: %w", err)
	}

	var sessions []SessionInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		info, ok, err := readSessionInfo(filepath.Join(m.dir, e.Name()), title)
		if err != nil || !ok {
			continue
		}
		// The file is only ever appended to, so it was last changed by
		// the last entry.
		info.Updated = fi.ModTime()
		sessions = append(sessions, info)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].Updated.After(sessions[j].Updated)
	})
	return sessions, nil
}

func (m *Manager) Open(id string) (*Store, State, error) {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil, State{}, fmt.Errorf("open session: %w", err)
	}
	suffix := "_" + id + ".jsonl"
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			s, state, err := open(filepath.Join(m.dir, e.Name()))
			if errors.Is(err, filelock.ErrLocked) {
				err = fmt.Errorf("session %s is open in another codebot", id)
			}
			return s, state, err
		}
	}
	return nil, State{}, fmt.Errorf("session %q not found", id)
}

func (m *Manager) Create(cwd string) (*Store, error) {
	return create(m.dir, cwd)
}

// errFound ends a scan at the message it looked for.
var errFound = errors.New("found")

// readSessionInfo reads path up to the user's first message; ok is false
// when there is none.
func readSessionInfo(path string, title func(agentcore.Message) (string, bool)) (info SessionInfo, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return SessionInfo{}, false, err
	}
	defer f.Close()

	first := true
	_, err = scanJSONLines(f, func(line []byte) error {
		var e entry
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		if first {
			first = false
			var h Header
			if e.Kind != entryHeader || json.Unmarshal(e.Data, &h) != nil {
				return errors.New("not a session file")
			}
			if h.Version != currentVersion {
				return fmt.Errorf("unsupported session version %d", h.Version)
			}
			info.ID, info.Cwd = h.SessionID, h.Cwd
			return nil
		}
		if e.Kind != entryMessage {
			return nil
		}
		var m agentcore.Message
		if err := json.Unmarshal(e.Data, &m); err != nil {
			return err
		}
		if info.Title, ok = title(m); ok {
			return errFound
		}
		return nil
	})
	if errors.Is(err, errFound) {
		err = nil
	}
	return info, ok, err
}
