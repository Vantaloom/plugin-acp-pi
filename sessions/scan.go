package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Summarize reads what a session list shows: id, folder, title (its name, else the first user message), times.
func Summarize(path string) (Session, error) {
	s, entries, err := readFile(path)
	if err != nil {
		return Session{}, err
	}
	if s.Name != "" {
		s.Title = shorten(s.Name, 60)
		return s, nil
	}
	for _, e := range activeBranch(entries) {
		if e.Type != "message" {
			continue
		}
		var m rawMessage
		if json.Unmarshal(e.Message, &m) == nil && m.Role == "user" {
			if text := plainText(contentBlocks(m.Content)); strings.TrimSpace(text) != "" {
				s.Title = shorten(text, 60)
				break
			}
		}
	}
	return s, nil
}

// sessionFiles lists the `.jsonl` files under the agent folder's sessions: those of one working folder, or all.
func sessionFiles(agentDir, cwd string) ([]string, error) {
	root := filepath.Join(agentDir, "sessions")
	if strings.TrimSpace(cwd) != "" {
		root = SessionDirFor(agentDir, cwd)
	}
	return walkSessionFiles(root)
}

// walkSessionFiles lists the `.jsonl` files under a folder (none when it does not exist).
func walkSessionFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if !d.IsDir() && strings.EqualFold(filepath.Ext(p), ".jsonl") {
			out = append(out, p)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

// SessionsDir is the user's pi session store under an agent folder.
func SessionsDir(agentDir string) string { return filepath.Join(agentDir, "sessions") }

// SessionFiles lists every session file under a session store (an agent folder's `sessions`, 「导入已有会话」 L45).
func SessionFiles(sessionsDir string) ([]adapterkit.SessionFile, error) {
	paths, err := walkSessionFiles(sessionsDir)
	if err != nil {
		return nil, fmt.Errorf("list pi sessions: %w", err)
	}
	out := make([]adapterkit.SessionFile, 0, len(paths))
	for _, p := range paths {
		sf, ok, err := adapterkit.StatSessionFile(p)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, sf)
		}
	}
	return out, nil
}

// Peek reads a session's list row without parsing the whole tree: the header (id, folder), the newest session name,
// else the first user message. A file without a session header, or with neither a name nor a user message, is hidden.
func Peek(path string) (adapterkit.SessionPeek, error) {
	f, err := os.Open(path)
	if err != nil {
		return adapterkit.SessionPeek{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), maxLine)
	var (
		peek      = adapterkit.SessionPeek{Hidden: true}
		first     = true
		name, ask string
	)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if first {
			first = false
			var h header
			if json.Unmarshal(line, &h) != nil || h.Type != "session" || strings.TrimSpace(h.ID) == "" {
				return peek, nil
			}
			peek.ID, peek.Cwd = h.ID, h.Cwd
			continue
		}
		switch {
		case bytes.Contains(line, []byte(`"session_info"`)):
			var e entry
			if json.Unmarshal(line, &e) == nil && e.Type == "session_info" {
				name = strings.TrimSpace(e.Name)
			}
		case ask == "" && bytes.Contains(line, []byte(`"user"`)):
			var e entry
			if json.Unmarshal(line, &e) != nil || e.Type != "message" {
				continue
			}
			var m rawMessage
			if json.Unmarshal(e.Message, &m) == nil && m.Role == "user" {
				ask = strings.TrimSpace(plainText(contentBlocks(m.Content)))
			}
		}
	}
	if err := sc.Err(); err != nil {
		return adapterkit.SessionPeek{}, err
	}
	peek.Title = adapterkit.ShortTitle(name, 80)
	if peek.Title == "" {
		peek.Title = adapterkit.ShortTitle(ask, 80)
	}
	peek.Hidden = peek.ID == "" || peek.Title == ""
	return peek, nil
}

// FindByID finds the file of a session by its id among all the agent folder's sessions.
func FindByID(agentDir, id string) (string, error) {
	return FindInStore(SessionsDir(agentDir), id)
}

// FindInStore finds the file of a session by its id under a session store.
func FindInStore(sessionsDir, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("session id is required")
	}
	files, err := walkSessionFiles(sessionsDir)
	if err != nil {
		return "", err
	}
	for _, p := range files {
		if strings.HasSuffix(filepath.Base(p), "_"+id+".jsonl") {
			return p, nil
		}
	}
	for _, p := range files {
		if s, err := Summarize(p); err == nil && s.ID == id {
			return p, nil
		}
	}
	return "", fmt.Errorf("no pi session %s under %s", id, sessionsDir)
}

// ExportPath is where an exported session goes so pi lists it for its folder: the folder's session directory under the
// user's agent folder, with pi's own file name.
func ExportPath(agentDir, cwd string, s Synthesis, id string) string {
	return filepath.Join(SessionDirFor(agentDir, cwd), SessionFileName(s.Created, id))
}
